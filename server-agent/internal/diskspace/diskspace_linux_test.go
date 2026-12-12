// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package diskspace

import (
	"os"
	"path/filepath"
	"testing"
)

// A container-like mount table: an overlay root, a bind-mounted volume of a
// block device, a tmpfs inside it and an NFS export, plus pseudo filesystems.
// Everything but ext4 is "nodev" in /proc/filesystems, and the ext4 volume is
// a bind (its root is a subdirectory of the device).
const fakeMountinfo = `216 149 0:65 / / rw,relatime - overlay overlay rw,lowerdir=/l,upperdir=/u,workdir=/w
218 216 0:88 / /proc rw,nosuid,nodev,noexec,relatime - proc proc rw
221 216 0:91 / /sys ro,nosuid,nodev,noexec,relatime - sysfs sysfs ro
230 216 254:1 /volumes/data /data rw,relatime - ext4 /dev/vda1 rw
231 230 0:95 / /data/tmp rw,nosuid,nodev - tmpfs tmpfs rw,size=65536k
232 216 0:96 / /mnt/models rw,relatime - nfs4 nas:/export/models rw,vers=4.2
`

const fakeFilesystems = "nodev\tsysfs\nnodev\ttmpfs\nnodev\tproc\nnodev\toverlay\nnodev\tnfs4\n\text4\n"

// fakeProc points gopsutil at a /proc holding fakeMountinfo.
func fakeProc(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "1", "mountinfo"), []byte(fakeMountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "filesystems"), []byte(fakeFilesystems), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOST_PROC", root)
	t.Setenv("HOST_PROC_MOUNTINFO", "")
}

// A directory lives on the filesystem of its longest containing mount point,
// whatever that filesystem is. The physical-only table dropped the "nodev"
// filesystems (overlay, tmpfs, NFS, CIFS, FUSE) and the bind mounts: here it
// was empty, so nothing resolved.
func TestPartitionsKeepNodevFilesystems(t *testing.T) {
	fakeProc(t)
	parts, err := Partitions()
	if err != nil {
		t.Fatal(err)
	}
	mounts := make([]string, len(parts))
	for i, p := range parts {
		mounts[i] = p.Mountpoint
	}
	for path, want := range map[string]string{
		"/srv/models":       "/",
		"/data/models":      "/data",
		"/data/tmp/job":     "/data/tmp",
		"/mnt/models/llama": "/mnt/models",
	} {
		if got := LongestMountPointFor(path, mounts, false); got != want {
			t.Errorf("volume of %s = %q, want %q (mounts %q)", path, got, want, mounts)
		}
	}
}
