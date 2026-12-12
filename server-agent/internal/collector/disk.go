// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package collector

import (
	"context"
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/sample"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// DiskDir is a configured storage/install directory to report on.
type DiskDir = sample.DiskDir

// DiskCollector reports capacity, free space and I/O counters of the volumes
// holding the given directories.
type DiskCollector interface {
	Collect(ctx context.Context, dirs []DiskDir) []sample.Disk
}

// diskPartitionTTL is how long the partition table is cached; mounts rarely
// change, and listing them is comparatively costly.
const diskPartitionTTL = 5 * time.Minute

// diskSource is the injectable gopsutil surface.
type diskSource interface {
	Usage(path string) (*disk.UsageStat, error)
	Partitions() ([]disk.PartitionStat, error)
	IOCounters() (map[string]disk.IOCountersStat, error)
}

type gopsutilDiskSource struct{}

func (gopsutilDiskSource) Usage(path string) (*disk.UsageStat, error) { return disk.Usage(path) }
func (gopsutilDiskSource) Partitions() ([]disk.PartitionStat, error) {
	return diskspace.Partitions()
}

func (gopsutilDiskSource) IOCounters() (map[string]disk.IOCountersStat, error) {
	return disk.IOCounters()
}

type diskCollector struct {
	src diskSource
	now func() time.Time

	mu         sync.Mutex
	partitions []disk.PartitionStat
	loadedAt   time.Time
	loaded     bool
	lastErr    map[string]string   // per key: last logged error text
	inflight   map[string]struct{} // keys with a source call still outstanding
}

// NewDiskCollector returns the gopsutil-backed collector.
func NewDiskCollector() DiskCollector { return newDiskCollector(gopsutilDiskSource{}) }

func newDiskCollector(src diskSource) *diskCollector {
	return &diskCollector{src: src, now: time.Now, lastErr: map[string]string{}, inflight: map[string]struct{}{}}
}

var errDiskCallOutstanding = errors.New("an earlier call is still blocked")

// callBounded runs fn off the caller's goroutine and waits for it or for ctx.
// The gopsutil calls take no context, so a hung network mount would otherwise
// block the whole collect loop. On timeout the goroutine is left to finish
// later; while it is outstanding no second call is started for the same key.
func callBounded[T any](ctx context.Context, c *diskCollector, key string, fn func() (T, error)) (T, error) {
	var zero T
	c.mu.Lock()
	if _, busy := c.inflight[key]; busy {
		c.mu.Unlock()
		return zero, errDiskCallOutstanding
	}
	c.inflight[key] = struct{}{}
	c.mu.Unlock()

	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn()
		c.mu.Lock()
		delete(c.inflight, key)
		c.mu.Unlock()
		ch <- result{v, err}
	}()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// Collect reports one entry per volume, in the order the volumes first appear
// in dirs. Directories on one volume are merged. A directory whose volume
// cannot be resolved is reported on its own under the opaque volume label
// "unresolved:<kind>" without I/O counters -- never under its path, which
// stays on the host. A directory whose usage cannot be read in time is
// skipped (logged once per change of error).
func (c *diskCollector) Collect(ctx context.Context, dirs []DiskDir) []sample.Disk {
	if len(dirs) == 0 {
		return nil
	}
	parts := c.cachedPartitions(ctx)
	counters := &lazyIOCounters{c: c}

	var out []sample.Disk
	index := map[string]int{}
	for _, d := range dirs {
		if ctx.Err() != nil {
			break
		}
		usage, ok := c.readUsage(ctx, d)
		if !ok {
			continue
		}
		part, ok := volumeFor(parts, d.Path)
		if !ok {
			out = append(out, sample.Disk{Volume: "unresolved:" + d.Kind, Dirs: []string{d.Kind}, TotalBytes: usage.Total, FreeBytes: usage.Free})
			continue
		}
		volume := part.Mountpoint
		if i, seen := index[volume]; seen {
			out[i].Dirs = append(out[i].Dirs, d.Kind)
			continue
		}
		entry := sample.Disk{Volume: volume, Dirs: []string{d.Kind}, TotalBytes: usage.Total, FreeBytes: usage.Free}
		if st, found := counters.forDevice(ctx, part.Device); found {
			r, w := st.ReadBytes, st.WriteBytes
			entry.ReadBytes, entry.WriteBytes = &r, &w
		}
		index[volume] = len(out)
		out = append(out, entry)
	}
	return out
}

// readUsage reads d's usage in time, logging a failure once per change of
// error and clearing the logged error on success. It reports false when the
// directory is to be skipped.
func (c *diskCollector) readUsage(ctx context.Context, d DiskDir) (*disk.UsageStat, bool) {
	path := d.Path
	usage, err := callBounded(ctx, c, "usage:"+path, func() (*disk.UsageStat, error) { return c.src.Usage(path) })
	if err != nil || usage == nil {
		c.logOnce(d, err)
		return nil, false
	}
	c.clearErr(d.Path)
	return usage, true
}

// lazyIOCounters loads the I/O counters at most once per Collect, on first
// use: only a resolved volume needs them.
type lazyIOCounters struct {
	c        *diskCollector
	counters map[string]disk.IOCountersStat
	loaded   bool
}

func (l *lazyIOCounters) get(ctx context.Context) map[string]disk.IOCountersStat {
	if !l.loaded {
		counters, err := callBounded(ctx, l.c, "iocounters", l.c.src.IOCounters)
		if err != nil {
			slog.Debug("disk io counters unavailable", "err", err)
		}
		l.counters, l.loaded = counters, true
	}
	return l.counters
}

// forDevice returns the I/O counters of a partition's device. Only a block
// device has them: an overlay, tmpfs or network source (nas:/export/sda,
// //nas/sda) is never matched, though its base name may equal a disk's.
func (l *lazyIOCounters) forDevice(ctx context.Context, device string) (disk.IOCountersStat, bool) {
	if !windowsPaths && !strings.HasPrefix(device, "/dev/") {
		return disk.IOCountersStat{}, false
	}
	st, found := l.get(ctx)[deviceKey(device)]
	return st, found
}

func (c *diskCollector) cachedPartitions(ctx context.Context) []disk.PartitionStat {
	c.mu.Lock()
	if c.loaded && c.now().Sub(c.loadedAt) < diskPartitionTTL {
		parts := c.partitions
		c.mu.Unlock()
		return parts
	}
	c.mu.Unlock()
	parts, err := callBounded(ctx, c, "partitions", c.src.Partitions)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		slog.Debug("disk partitions unavailable", "err", err)
		// Keep serving the stale table rather than losing the volume names.
		return c.partitions
	}
	c.partitions, c.loaded, c.loadedAt = parts, true, c.now()
	return parts
}

func (c *diskCollector) logOnce(d DiskDir, err error) {
	msg := "no usage"
	if err != nil {
		msg = err.Error()
	}
	c.mu.Lock()
	changed := c.lastErr[d.Path] != msg
	c.lastErr[d.Path] = msg
	c.mu.Unlock()
	if changed {
		slog.Warn("disk usage unavailable; directory skipped", "kind", d.Kind, "path", d.Path, "err", msg)
	}
}

func (c *diskCollector) clearErr(path string) {
	c.mu.Lock()
	delete(c.lastErr, path)
	c.mu.Unlock()
}

// windowsPaths selects the Windows path rules for matching directories to
// mount points; a variable so tests can exercise a Windows mount table.
var windowsPaths = runtime.GOOS == "windows"

// volumeFor returns the partition with the longest mount point that contains
// path.
func volumeFor(parts []disk.PartitionStat, path string) (disk.PartitionStat, bool) {
	mounts := make([]string, len(parts))
	for i, p := range parts {
		mounts[i] = p.Mountpoint
	}
	m := diskspace.LongestMountPointFor(path, mounts, windowsPaths)
	if m == "" {
		return disk.PartitionStat{}, false
	}
	for _, p := range parts {
		if p.Mountpoint == m {
			return p, true
		}
	}
	return disk.PartitionStat{}, false
}

// deviceKey maps a partition device to its IOCounters key: the base name
// (sda1, nvme0n1p2), or the drive letter on Windows ("C:").
func deviceKey(device string) string {
	if vol := filepath.VolumeName(device); vol != "" {
		return vol
	}
	if i := strings.LastIndexAny(device, `/\`); i >= 0 {
		return device[i+1:]
	}
	return device
}
