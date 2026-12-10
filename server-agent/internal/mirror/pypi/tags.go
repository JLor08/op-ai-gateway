// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pypi

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Target is the platform a pypi prefill resolves for.
type Target struct {
	Arch      string // x86_64 | aarch64
	PyMinor   int    // Python 3.X → X
	Manylinux [2]int // glibc version, e.g. {2, 28}
}

const defaultManylinux = "2_28"

var (
	platforms = map[string]string{"linux-x86_64": "x86_64", "linux-aarch64": "aarch64"}
	// platformEnum keeps the descriptor's order.
	platformEnum    = []string{"linux-x86_64", "linux-aarch64"}
	pythonPattern   = `^3\.[0-9]{1,2}$`
	pythonVersionRe = regexp.MustCompile(pythonPattern)
	manylinuxEnum   = func() []string {
		var out []string
		for minor := 17; minor <= 40; minor++ {
			out = append(out, "2_"+strconv.Itoa(minor))
		}
		return out
	}()
)

// ParseTarget reads the target fields of a pypi prefill entry and returns
// the target and the uv platform triple (<arch>-manylinux_<a>_<b>). A missing
// manylinux means 2_28.
func ParseTarget(fields map[string]string) (Target, string, error) {
	arch, ok := platforms[fields["platform"]]
	if !ok {
		return Target{}, "", errors.New("pypi target: platform must be linux-x86_64 or linux-aarch64")
	}
	py := fields["python_version"]
	if !pythonVersionRe.MatchString(py) {
		return Target{}, "", errors.New("pypi target: python_version must look like 3.12")
	}
	minor, _ := strconv.Atoi(strings.TrimPrefix(py, "3."))
	ml := fields["manylinux"]
	if ml == "" {
		ml = defaultManylinux
	}
	if !slices.Contains(manylinuxEnum, ml) {
		return Target{}, "", errors.New("pypi target: manylinux must be between 2_17 and 2_40")
	}
	glibc, _ := parseGlibc(ml)
	return Target{Arch: arch, PyMinor: minor, Manylinux: glibc}, arch + "-manylinux_" + ml, nil
}

// WheelMatches reports whether a wheel file could be installed on t. It is
// no resolver: it accepts every wheel whose tags t could install, by the
// rule below, and may accept some a resolver would not pick.
//
// The python tags must hold cp3<minor>, py3, py3<minor> or py2.py3 — or the
// ABI tag is abi3 with a cp3N, N <= minor. The platform tags must hold any,
// linux_<arch>, a legacy manylinux tag (manylinux1 = 2_5, manylinux2010 =
// 2_12, manylinux2014 = 2_17) or manylinux_<a>_<b>_<arch>, each with a glibc
// version no newer than t's. Compressed tag sets (a.b) are expanded.
func WheelMatches(filename string, t Target) bool {
	stem, ok := strings.CutSuffix(filename, ".whl")
	if !ok {
		return false
	}
	parts := strings.Split(stem, "-")
	if len(parts) != 5 && len(parts) != 6 {
		return false
	}
	n := len(parts)
	pyTags := strings.Split(parts[n-3], ".")
	abiTags := strings.Split(parts[n-2], ".")
	platTags := strings.Split(parts[n-1], ".")
	return pythonMatches(pyTags, abiTags, t.PyMinor) && slices.ContainsFunc(platTags, func(p string) bool { return platformMatches(p, t) })
}

func pythonMatches(pyTags, abiTags []string, minor int) bool {
	cp := "cp3" + strconv.Itoa(minor)
	if slices.ContainsFunc(pyTags, func(p string) bool { return p == cp || p == "py3" || p == "py3"+strconv.Itoa(minor) }) {
		return true
	}
	if !slices.Contains(abiTags, "abi3") {
		return false
	}
	return slices.ContainsFunc(pyTags, func(p string) bool {
		rest, ok := strings.CutPrefix(p, "cp3")
		if !ok || rest == "" {
			return false
		}
		n, err := strconv.Atoi(rest)
		return err == nil && n <= minor
	})
}

// legacyManylinux maps the pre-PEP 600 tags to their glibc versions.
var legacyManylinux = map[string][2]int{"manylinux1": {2, 5}, "manylinux2010": {2, 12}, "manylinux2014": {2, 17}}

func platformMatches(tag string, t Target) bool {
	if tag == "any" || tag == "linux_"+t.Arch {
		return true
	}
	base, ok := strings.CutSuffix(tag, "_"+t.Arch)
	if !ok {
		return false
	}
	glibc, ok := legacyManylinux[base]
	if !ok {
		v, isPEP600 := strings.CutPrefix(base, "manylinux_")
		if !isPEP600 {
			return false
		}
		if glibc, ok = parseGlibc(v); !ok {
			return false
		}
	}
	return glibc[0] < t.Manylinux[0] || (glibc[0] == t.Manylinux[0] && glibc[1] <= t.Manylinux[1])
}

// parseGlibc parses "<a>_<b>".
func parseGlibc(s string) ([2]int, bool) {
	a, b, ok := strings.Cut(s, "_")
	if !ok {
		return [2]int{}, false
	}
	major, err1 := strconv.Atoi(a)
	minor, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || major < 0 || minor < 0 {
		return [2]int{}, false
	}
	return [2]int{major, minor}, true
}
