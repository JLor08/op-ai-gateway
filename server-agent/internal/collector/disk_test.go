// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package collector

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/sample"
	"testing"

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
	got := newDiskCollector(src).Collect(context.Background(), []sample.DiskDir{
		{Kind: "storage_models", Path: "/bad"},
		{Kind: "install_models", Path: "/ok"},
	})
	if len(got) != 1 || got[0].Dirs[0] != "install_models" || got[0].TotalBytes != 10 {
		t.Fatalf("disks = %+v, want only the working dir", got)
	}
	// A second pass with the same failure must not panic or duplicate.
	if again := newDiskCollector(src).Collect(context.Background(), nil); len(again) != 0 {
		t.Errorf("no dirs => no disks, got %+v", again)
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

func TestDiskCollectorReal(t *testing.T) {
	dir := t.TempDir()
	got := NewDiskCollector().Collect(context.Background(), []sample.DiskDir{{Kind: "storage_models", Path: dir}})
	if len(got) != 1 {
		t.Fatalf("disks = %+v", got)
	}
	if got[0].TotalBytes == 0 || got[0].FreeBytes > got[0].TotalBytes {
		t.Errorf("implausible usage: %+v", got[0])
	}
	if got[0].Volume == "" {
		t.Errorf("empty volume: %+v", got[0])
	}
}
