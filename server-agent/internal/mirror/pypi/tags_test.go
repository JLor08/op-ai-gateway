// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pypi

import "testing"

func TestWheelMatches(t *testing.T) {
	x86py312 := Target{Arch: "x86_64", PyMinor: 12, Manylinux: [2]int{2, 28}}
	x86py311 := Target{Arch: "x86_64", PyMinor: 11, Manylinux: [2]int{2, 28}}
	armpy312 := Target{Arch: "aarch64", PyMinor: 12, Manylinux: [2]int{2, 28}}
	x86py312ml217 := Target{Arch: "x86_64", PyMinor: 12, Manylinux: [2]int{2, 17}}
	armpy39ml217 := Target{Arch: "aarch64", PyMinor: 9, Manylinux: [2]int{2, 17}}
	all := []Target{x86py312, x86py311, armpy312, x86py312ml217, armpy39ml217}

	const (
		torch = "torch-2.8.0+cu128-cp312-cp312-manylinux_2_28_x86_64.whl"
		vllm  = "vllm-0.11.0-cp38-abi3-manylinux1_x86_64.whl"
		six   = "six-1.17.0-py2.py3-none-any.whl"
		musl  = "numpy-2.3.4-cp312-cp312-musllinux_1_2_x86_64.whl"
	)
	cases := []struct {
		file string
		t    Target
		want bool
	}{
		{torch, x86py312, true},
		{torch, x86py311, false},
		{torch, armpy312, false},
		{torch, x86py312ml217, false},
		{vllm, x86py312, true},
		{vllm, Target{Arch: "x86_64", PyMinor: 7, Manylinux: [2]int{2, 28}}, false}, // abi3 needs cp38 <= target
		{vllm, armpy312, false},
		{musl, x86py312, false},
		{musl, x86py311, false},
		{musl, armpy312, false},
		{musl, x86py312ml217, false},
		// compressed tag sets
		{"numpy-2.3.4-cp312-cp312-manylinux_2_27_x86_64.manylinux_2_28_x86_64.whl", x86py312, true},
		{"numpy-2.3.4-cp312-cp312-manylinux2014_aarch64.manylinux_2_17_aarch64.whl", armpy312, true},
		{"numpy-2.3.4-cp312-cp312-manylinux2014_aarch64.manylinux_2_17_aarch64.whl", x86py312, false},
		{"pkg-1.0-py3-none-any.whl", x86py311, true},
		{"pkg-1.0-py312-none-any.whl", x86py312, true},
		{"pkg-1.0-py312-none-any.whl", x86py311, false},
		{"pkg-1.0-1build-cp312-cp312-linux_x86_64.whl", x86py312, true}, // build tag
		{"pkg-1.0-cp312-cp312-manylinux2010_x86_64.whl", x86py312ml217, true},
		{"pkg-1.0-py2-none-any.whl", x86py312, false},
		{"pkg-1.0-cp312-cp312-win_amd64.whl", x86py312, false},
		{"pkg-1.0.tar.gz", x86py312, false},
		{"broken.whl", x86py312, false},
	}
	for _, c := range cases {
		if got := WheelMatches(c.file, c.t); got != c.want {
			t.Errorf("WheelMatches(%q, %+v) = %v, want %v", c.file, c.t, got, c.want)
		}
	}
	for _, tg := range all {
		if !WheelMatches(six, tg) {
			t.Errorf("WheelMatches(%q, %+v) = false, want true", six, tg)
		}
	}
}

func TestParseTarget(t *testing.T) {
	tg, triple, err := ParseTarget(map[string]string{"platform": "linux-x86_64", "python_version": "3.12"})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Target{Arch: "x86_64", PyMinor: 12, Manylinux: [2]int{2, 28}}); tg != want {
		t.Fatalf("target = %+v, want %+v", tg, want)
	}
	if triple != "x86_64-manylinux_2_28" {
		t.Fatalf("triple = %q", triple)
	}

	tg, triple, err = ParseTarget(map[string]string{"platform": "linux-aarch64", "python_version": "3.9", "manylinux": "2_17"})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Target{Arch: "aarch64", PyMinor: 9, Manylinux: [2]int{2, 17}}); tg != want || triple != "aarch64-manylinux_2_17" {
		t.Fatalf("target = %+v, triple = %q", tg, triple)
	}

	for _, bad := range []map[string]string{
		{"platform": "linux-x86_64", "python_version": "3.1x"},
		{"platform": "linux-x86_64", "python_version": "2.7"},
		{"platform": "linux-x86_64", "python_version": "3.123"},
		{"platform": "linux-x86_64"},
		{"python_version": "3.12"},
		{"platform": "linux-armv7l", "python_version": "3.12"},
		{"platform": "linux-x86_64", "python_version": "3.12", "manylinux": "2_16"},
		{"platform": "linux-x86_64", "python_version": "3.12", "manylinux": "2_41"},
		{"platform": "linux-x86_64", "python_version": "3.12", "manylinux": "2_028"},
	} {
		if _, _, err := ParseTarget(bad); err == nil {
			t.Errorf("ParseTarget(%v) = nil error, want an error", bad)
		}
	}
}
