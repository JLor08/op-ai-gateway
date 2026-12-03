// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package cliversion finds a client CLI on PATH and reads its version with
// `<cli> --version`. It only informs: the targets warn about an outdated
// client but never refuse to work because of a version.
package cliversion

import (
	"bytes"
	"context"
	"fmt"
	"op-ai-gateway-connect/internal/target"
	"op-ai-gateway-connect/internal/targetutil"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// timeout bounds one `--version` run; a variable so tests can shorten it.
var timeout = 5 * time.Second

// maxOutput caps what is kept of the CLI's output.
const maxOutput = 4096

// Version is the x.y.z core of a CLI version (a pre-release suffix is
// ignored).
type Version struct{ Major, Minor, Patch int }

func (v Version) String() string { return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch) }

// Less reports whether v is older than o.
func (v Version) Less(o Version) bool {
	if v.Major != o.Major {
		return v.Major < o.Major
	}
	if v.Minor != o.Minor {
		return v.Minor < o.Minor
	}
	return v.Patch < o.Patch
}

var reVersion = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// Parse returns the first x.y.z in s.
func Parse(s string) (Version, bool) {
	m := reVersion.FindStringSubmatch(s)
	if m == nil {
		return Version{}, false
	}
	var parts [3]int
	for i := range parts {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return Version{}, false
		}
		parts[i] = n
	}
	return Version{parts[0], parts[1], parts[2]}, true
}

// cappedBuffer keeps the first maxOutput bytes and discards the rest.
type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := maxOutput - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// Read runs `binary --version` directly (no shell, no stdin, stderr
// discarded) for at most 5 s in the child environment env (nil inherits) and
// working directory dir ("" keeps the current one), and parses its output. A
// CLI that cannot be started, fails, hangs or prints no x.y.z yields false.
func Read(ctx context.Context, binary string, env []string, dir string) (Version, bool) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var out cappedBuffer
	cmd := exec.CommandContext(ctx, binary, "--version")
	cmd.Env = env
	cmd.Dir = dir
	cmd.Stdout = &out
	cmd.WaitDelay = time.Second // a descendant holding the pipe must not outlive the deadline
	if err := cmd.Run(); err != nil {
		return Version{}, false
	}
	return Parse(out.String())
}

// Find looks name up in the PATH of env, like exec.LookPath but on the
// injectable environment: relative PATH entries are skipped, and on Windows
// only the native name.exe counts (a .cmd/.ps1 wrapper would need a shell).
func Find(env target.Env, name string) (string, bool) {
	file := name
	if env.GOOS == "windows" {
		file += ".exe"
	}
	for _, dir := range filepath.SplitList(targetutil.Getenv(env, "PATH")) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, file)
		info, err := os.Stat(p)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if env.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
			continue
		}
		return p, true
	}
	return "", false
}
