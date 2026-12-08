// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestIngestStoresDisks(t *testing.T) {
	req, _ := ingestReq(t, `{"host":{"cpu_util_pct":1},"disks":[
		{"volume":"/data","dirs":["storage_models","install_models"],"total_bytes":1000,"free_bytes":400,"read_bytes":11,"write_bytes":22},
		{"volume":"unresolved:install_binaries","dirs":["install_binaries"],"total_bytes":5,"free_bytes":5}]}`)
	s, err := telemetrySampleFromRequest(req, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Disks) != 2 {
		t.Fatalf("disks = %+v", s.Disks)
	}
	d := s.Disks[0]
	if d.Volume != "/data" || d.TotalBytes != 1000 || d.FreeBytes != 400 ||
		!reflect.DeepEqual(d.Dirs, []string{"storage_models", "install_models"}) ||
		d.ReadBytes == nil || *d.ReadBytes != 11 || d.WriteBytes == nil || *d.WriteBytes != 22 {
		t.Errorf("disk0 = %+v", d)
	}
	if s.Disks[1].Volume != "unresolved:install_binaries" || s.Disks[1].ReadBytes != nil || s.Disks[1].WriteBytes != nil {
		t.Errorf("opaque volume must be kept without counters: %+v", s.Disks[1])
	}
}

func TestIngestDropsImplausibleDiskEntries(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"host":{"cpu_util_pct":1},"disks":[
		{"volume":"/free-gt-total","dirs":["storage_models"],"total_bytes":10,"free_bytes":11},
		{"volume":"/zero","dirs":["storage_models"],"total_bytes":0,"free_bytes":0},
		{"volume":"/unknown-kind","dirs":["bogus"],"total_bytes":10,"free_bytes":1},
		{"volume":"","dirs":["storage_models"],"total_bytes":10,"free_bytes":1},
		{"volume":"/mixed","dirs":["bogus","install_models"],"total_bytes":10,"free_bytes":1},
		{"volume":"/mixed","dirs":["storage_models"],"total_bytes":99,"free_bytes":9}`)
	for i := 0; i < 16; i++ {
		fmt.Fprintf(&b, `,{"volume":"/v%d","dirs":["storage_binaries"],"total_bytes":10,"free_bytes":1}`, i)
	}
	b.WriteString(`]}`)
	req, _ := ingestReq(t, b.String())
	s, err := telemetrySampleFromRequest(req, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Disks) != 16 {
		t.Fatalf("want cap of 16 entries, got %d", len(s.Disks))
	}
	if s.Disks[0].Volume != "/mixed" || !reflect.DeepEqual(s.Disks[0].Dirs, []string{"install_models"}) {
		t.Errorf("first kept entry = %+v", s.Disks[0])
	}
	for _, d := range s.Disks {
		if strings.HasPrefix(d.Volume, "/free") || d.Volume == "/zero" || d.Volume == "/unknown-kind" || d.Volume == "" {
			t.Errorf("implausible entry kept: %+v", d)
		}
	}
	if s.Disks[0].TotalBytes != 10 {
		t.Errorf("duplicate volume must keep the first entry, got %+v", s.Disks[0])
	}
	if s.Disks[15].Volume != "/v14" {
		t.Errorf("17th valid entry must be dropped, last = %s", s.Disks[15].Volume)
	}
}

func TestIngestWithoutDisksStoresEmpty(t *testing.T) {
	req, _ := ingestReq(t, `{"host":{"cpu_util_pct":1}}`)
	s, err := telemetrySampleFromRequest(req, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if s.Disks == nil || len(s.Disks) != 0 {
		t.Errorf("disks = %#v, want empty non-nil", s.Disks)
	}
}
