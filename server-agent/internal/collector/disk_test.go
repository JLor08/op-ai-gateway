// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package collector

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"op-ai-server-agent/internal/sample"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/disk"
)

// fakeDiskSource is an injected usage/partition/io-counter source so the
// collector's logic is testable on any OS.
type fakeDiskSource struct {
	usage      map[string]*disk.UsageStat
	usageErr   map[string]error
	partitions []disk.PartitionStat
	counters   map[string]disk.IOCountersStat
}

func (f *fakeDiskSource) Usage(path string) (*disk.UsageStat, error) {
	if err := f.usageErr[path]; err != nil {
		return nil, err
	}
	return f.usage[path], nil
}

func (f *fakeDiskSource) Partitions() ([]disk.PartitionStat, error) { return f.partitions, nil }

func (f *fakeDiskSource) IOCounters() (map[string]disk.IOCountersStat, error) {
	return f.counters, nil
}

func TestDiskCollectorMergesDirsOnOneVolume(t *testing.T) {
	src := &fakeDiskSource{
		usage: map[string]*disk.UsageStat{
			"/srv/a": {Total: 1000, Free: 400},
			"/srv/b": {Total: 1000, Free: 400},
			"/data":  {Total: 5000, Free: 100},
		},
		partitions: []disk.PartitionStat{
			{Device: "/dev/sda1", Mountpoint: "/"},
			{Device: "/dev/nvme0n1p2", Mountpoint: "/srv"},
			{Device: "/dev/sdb1", Mountpoint: "/data"},
		},
		counters: map[string]disk.IOCountersStat{
			"nvme0n1p2": {ReadBytes: 11, WriteBytes: 22},
			"sdb1":      {ReadBytes: 0, WriteBytes: 0},
		},
	}
	got := newDiskCollector(src).Collect(context.Background(), []sample.DiskDir{
		{Kind: "storage_models", Path: "/srv/a"},
		{Kind: "install_models", Path: "/srv/b"},
		{Kind: "install_binaries", Path: "/data"},
	})
	if len(got) != 2 {
		t.Fatalf("disks = %+v, want 2 volumes", got)
	}
	srv := got[0]
	if srv.Volume != "/srv" || srv.TotalBytes != 1000 || srv.FreeBytes != 400 {
		t.Errorf("srv entry = %+v", srv)
	}
	if len(srv.Dirs) != 2 || srv.Dirs[0] != "storage_models" || srv.Dirs[1] != "install_models" {
		t.Errorf("srv dirs = %v, want both kinds in input order", srv.Dirs)
	}
	if srv.ReadBytes == nil || *srv.ReadBytes != 11 || srv.WriteBytes == nil || *srv.WriteBytes != 22 {
		t.Errorf("srv counters = %v/%v", srv.ReadBytes, srv.WriteBytes)
	}
	data := got[1]
	if data.Volume != "/data" || data.ReadBytes == nil || *data.ReadBytes != 0 {
		t.Errorf("zero counters must be reported, not omitted: %+v", data)
	}
}

func TestDiskCollectorSkipsFailingDir(t *testing.T) {
	src := &fakeDiskSource{
		usage:    map[string]*disk.UsageStat{"/ok": {Total: 10, Free: 5}},
		usageErr: map[string]error{"/bad": errors.New("boom")},
		partitions: []disk.PartitionStat{
			{Device: "/dev/sda1", Mountpoint: "/"},
		},
	}
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	c := newDiskCollector(src)
	dirs := []sample.DiskDir{
		{Kind: "storage_models", Path: "/bad"},
		{Kind: "install_models", Path: "/ok"},
	}
	for range 2 {
		got := c.Collect(context.Background(), dirs)
		if len(got) != 1 || got[0].Dirs[0] != "install_models" || got[0].TotalBytes != 10 {
			t.Fatalf("disks = %+v, want only the working dir", got)
		}
	}
	if n := strings.Count(logs.String(), "boom"); n != 1 {
		t.Errorf("error logged %d times, want once: %s", n, logs.String())
	}
}

func TestDiskCollectorUnresolvedVolumeIsOpaque(t *testing.T) {
	src := &fakeDiskSource{
		usage: map[string]*disk.UsageStat{
			"/secret/a": {Total: 100, Free: 30},
			"/secret/b": {Total: 100, Free: 30},
		},
		counters: map[string]disk.IOCountersStat{"sda": {ReadBytes: 1, WriteBytes: 2}},
		// No partition contains the dirs.
		partitions: []disk.PartitionStat{{Device: "/dev/sda", Mountpoint: "/elsewhere"}},
	}
	got := newDiskCollector(src).Collect(context.Background(), []sample.DiskDir{
		{Kind: "storage_models", Path: "/secret/a"},
		{Kind: "install_models", Path: "/secret/b"},
	})
	if len(got) != 2 {
		t.Fatalf("disks = %+v, want one entry per unresolved dir", got)
	}
	for i, kind := range []string{"storage_models", "install_models"} {
		d := got[i]
		if d.Volume != "unresolved:"+kind || len(d.Dirs) != 1 || d.Dirs[0] != kind {
			t.Errorf("entry %d = %+v", i, d)
		}
		if d.TotalBytes != 100 || d.FreeBytes != 30 {
			t.Errorf("entry %d must still carry space: %+v", i, d)
		}
		if d.ReadBytes != nil || d.WriteBytes != nil {
			t.Errorf("entry %d must have no counters: %+v", i, d)
		}
		if strings.Contains(d.Volume, "secret") {
			t.Errorf("volume leaks the path: %q", d.Volume)
		}
	}
}

// blockingDiskSource blocks Usage until released and counts the calls.
type blockingDiskSource struct {
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingDiskSource) Usage(string) (*disk.UsageStat, error) {
	b.calls.Add(1)
	<-b.release
	return &disk.UsageStat{Total: 10, Free: 5}, nil
}

func (b *blockingDiskSource) Partitions() ([]disk.PartitionStat, error) {
	return []disk.PartitionStat{{Device: "/dev/sda1", Mountpoint: "/"}}, nil
}

func (b *blockingDiskSource) IOCounters() (map[string]disk.IOCountersStat, error) { return nil, nil }

func TestDiskCollectorBoundsAHungMount(t *testing.T) {
	src := &blockingDiskSource{release: make(chan struct{})}
	c := newDiskCollector(src)
	dirs := []sample.DiskDir{{Kind: "storage_models", Path: "/hung"}}

	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		start := time.Now()
		got := c.Collect(ctx, dirs)
		cancel()
		if len(got) != 0 {
			t.Fatalf("hung dir reported: %+v", got)
		}
		if el := time.Since(start); el > 2*time.Second {
			t.Fatalf("Collect blocked for %v on a hung mount", el)
		}
	}
	if n := src.calls.Load(); n != 1 {
		t.Errorf("Usage started %d times, want 1 (no second call while one is outstanding)", n)
	}

	// Once the hung call finishes the dir is collected again.
	close(src.release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := c.Collect(context.Background(), dirs)
		if len(got) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("dir never recovered after the blocked call returned")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDiskCollectorCountersAbsentWhenDeviceUnknown(t *testing.T) {
	src := &fakeDiskSource{
		usage:      map[string]*disk.UsageStat{"/x": {Total: 10, Free: 5}},
		partitions: []disk.PartitionStat{{Device: "/dev/mapper/unknown", Mountpoint: "/"}},
		counters:   map[string]disk.IOCountersStat{"sda": {ReadBytes: 1}},
	}
	got := newDiskCollector(src).Collect(context.Background(), []sample.DiskDir{{Kind: "storage_models", Path: "/x"}})
	if len(got) != 1 {
		t.Fatalf("disks = %+v", got)
	}
	if got[0].ReadBytes != nil || got[0].WriteBytes != nil {
		t.Errorf("counters must be nil for an unknown device: %+v", got[0])
	}
}

// The mount table holds network, tmpfs and overlay mounts too. Each resolves
// as its own volume, but only a block device carries I/O counters: an NFS or
// CIFS source whose base name equals a disk's ("sda") must not borrow them.
func TestDiskCollectorNonBlockMountsHaveNoCounters(t *testing.T) {
	src := &fakeDiskSource{
		usage: map[string]*disk.UsageStat{
			"/srv/a":            {Total: 100, Free: 50},
			"/mnt/nfs/models":   {Total: 200, Free: 80},
			"/mnt/cifs/models":  {Total: 300, Free: 90},
			"/run/scratch/jobs": {Total: 10, Free: 9},
		},
		partitions: []disk.PartitionStat{
			{Device: "overlay", Mountpoint: "/", Fstype: "overlay"},
			{Device: "/dev/sda1", Mountpoint: "/srv", Fstype: "ext4"},
			{Device: "nas:/export/sda", Mountpoint: "/mnt/nfs", Fstype: "nfs4"},
			{Device: "//nas/sda", Mountpoint: "/mnt/cifs", Fstype: "cifs"},
			{Device: "tmpfs", Mountpoint: "/run/scratch", Fstype: "tmpfs"},
		},
		counters: map[string]disk.IOCountersStat{
			"sda":     {ReadBytes: 1, WriteBytes: 2},
			"sda1":    {ReadBytes: 3, WriteBytes: 4},
			"overlay": {ReadBytes: 5, WriteBytes: 6},
			"tmpfs":   {ReadBytes: 7, WriteBytes: 8},
		},
	}
	got := newDiskCollector(src).Collect(context.Background(), []sample.DiskDir{
		{Kind: "storage_models", Path: "/srv/a"},
		{Kind: "nfs_models", Path: "/mnt/nfs/models"},
		{Kind: "cifs_models", Path: "/mnt/cifs/models"},
		{Kind: "scratch", Path: "/run/scratch/jobs"},
	})
	if len(got) != 4 {
		t.Fatalf("disks = %+v", got)
	}
	for i, want := range []string{"/srv", "/mnt/nfs", "/mnt/cifs", "/run/scratch"} {
		if got[i].Volume != want {
			t.Errorf("disk %d volume = %q, want %q", i, got[i].Volume, want)
		}
	}
	if got[0].ReadBytes == nil || *got[0].ReadBytes != 3 || *got[0].WriteBytes != 4 {
		t.Errorf("block device must carry its counters: %+v", got[0])
	}
	for _, d := range got[1:] {
		if d.ReadBytes != nil || d.WriteBytes != nil {
			t.Errorf("non-block mount %s must have no counters: read %v write %v", d.Volume, d.ReadBytes, d.WriteBytes)
		}
	}
}

func TestDiskCollectorReal(t *testing.T) {
	dir := t.TempDir()
	got := NewDiskCollector().Collect(context.Background(), []sample.DiskDir{{Kind: "storage_models", Path: dir}})
	if len(got) != 1 {
		t.Fatalf("disks = %+v", got)
	}
	if got[0].TotalBytes == 0 || got[0].FreeBytes > got[0].TotalBytes {
		t.Errorf("implausible usage: %+v", got[0])
	}
	if got[0].Volume == "" || got[0].Volume == dir || strings.HasPrefix(got[0].Volume, "unresolved:") {
		t.Errorf("volume must be a real mount point or drive, got %q (dir %q)", got[0].Volume, dir)
	}
}

// A Windows mount table as gopsutil reports it: drives as "C:" (no
// separator), the I/O counters keyed by the same "C:". The models and binary
// dirs on C: must merge into one volume that carries the counters.
func TestDiskCollectorWindowsDrivesMergeWithCounters(t *testing.T) {
	prev := windowsPaths
	windowsPaths = true
	t.Cleanup(func() { windowsPaths = prev })

	src := &fakeDiskSource{
		usage: map[string]*disk.UsageStat{
			`C:\ai\models`: {Total: 1000, Free: 400},
			`C:\ai\bin`:    {Total: 1000, Free: 400},
			`D:\store`:     {Total: 5000, Free: 100},
		},
		partitions: []disk.PartitionStat{
			{Device: "C:", Mountpoint: "C:"},
			{Device: "D:", Mountpoint: "D:"},
		},
		counters: map[string]disk.IOCountersStat{
			"C:": {ReadBytes: 11, WriteBytes: 22},
			"D:": {ReadBytes: 33, WriteBytes: 44},
		},
	}
	got := newDiskCollector(src).Collect(context.Background(), []sample.DiskDir{
		{Kind: "install_models", Path: `C:\ai\models`},
		{Kind: "install_binaries", Path: `C:\ai\bin`},
		{Kind: "storage_models", Path: `D:\store`},
	})
	if len(got) != 2 {
		t.Fatalf("disks = %+v, want 2 volumes (C: merged, D:)", got)
	}
	c := got[0]
	if c.Volume != "C:" || len(c.Dirs) != 2 || c.Dirs[0] != "install_models" || c.Dirs[1] != "install_binaries" {
		t.Errorf("C: entry = %+v, want both install kinds on C:", c)
	}
	if c.ReadBytes == nil || *c.ReadBytes != 11 || c.WriteBytes == nil || *c.WriteBytes != 22 {
		t.Errorf("C: counters = %v/%v, want 11/22", c.ReadBytes, c.WriteBytes)
	}
	if d := got[1]; d.Volume != "D:" || d.ReadBytes == nil || *d.ReadBytes != 33 {
		t.Errorf("D: entry = %+v", d)
	}
}
