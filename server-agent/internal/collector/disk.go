// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package collector

import (
	"context"
	"log/slog"
	"op-ai-server-agent/internal/sample"
	"path/filepath"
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
	return disk.Partitions(false)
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
	lastErr    map[string]string // per path: last logged error text
}

// NewDiskCollector returns the gopsutil-backed collector.
func NewDiskCollector() DiskCollector { return newDiskCollector(gopsutilDiskSource{}) }

func newDiskCollector(src diskSource) *diskCollector {
	return &diskCollector{src: src, now: time.Now, lastErr: map[string]string{}}
}

// Collect reports one entry per volume, in the order the volumes first appear
// in dirs. Directories on one volume are merged. A directory whose usage
// cannot be read is skipped (logged once per change of error).
func (c *diskCollector) Collect(ctx context.Context, dirs []DiskDir) []sample.Disk {
	if len(dirs) == 0 {
		return nil
	}
	parts := c.cachedPartitions()
	var counters map[string]disk.IOCountersStat
	countersLoaded := false

	var out []sample.Disk
	index := map[string]int{}
	for _, d := range dirs {
		if ctx.Err() != nil {
			break
		}
		usage, err := c.src.Usage(d.Path)
		if err != nil || usage == nil {
			c.logOnce(d, err)
			continue
		}
		c.clearErr(d.Path)
		part, ok := volumeFor(parts, d.Path)
		volume := part.Mountpoint
		if !ok {
			volume = d.Path
		}
		if i, seen := index[volume]; seen {
			out[i].Dirs = append(out[i].Dirs, d.Kind)
			continue
		}
		entry := sample.Disk{Volume: volume, Dirs: []string{d.Kind}, TotalBytes: usage.Total, FreeBytes: usage.Free}
		if ok {
			if !countersLoaded {
				counters, err = c.src.IOCounters()
				if err != nil {
					slog.Debug("disk io counters unavailable", "err", err)
				}
				countersLoaded = true
			}
			if st, found := counters[deviceKey(part.Device)]; found {
				r, w := st.ReadBytes, st.WriteBytes
				entry.ReadBytes, entry.WriteBytes = &r, &w
			}
		}
		index[volume] = len(out)
		out = append(out, entry)
	}
	return out
}

func (c *diskCollector) cachedPartitions() []disk.PartitionStat {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded && c.now().Sub(c.loadedAt) < diskPartitionTTL {
		return c.partitions
	}
	parts, err := c.src.Partitions()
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

// volumeFor returns the partition with the longest mount point that contains
// path.
func volumeFor(parts []disk.PartitionStat, path string) (disk.PartitionStat, bool) {
	var best disk.PartitionStat
	found := false
	for _, p := range parts {
		if p.Mountpoint == "" || !mountContains(p.Mountpoint, path) {
			continue
		}
		if !found || len(p.Mountpoint) > len(best.Mountpoint) {
			best, found = p, true
		}
	}
	return best, found
}

// mountContains reports whether path is the mount point or lies beneath it,
// on a path-boundary (so /srv does not contain /srv2). Windows drive letters
// compare case-insensitively.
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
