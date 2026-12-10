// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// execWaitDelay bounds how long a resolver that was killed (timeout or
// cancellation) may keep its output pipes open.
const execWaitDelay = 5 * time.Second

// compileArgs is the uv argv (after the program name) resolving the spec on
// stdin for a target, with defaultIndex as the default index and extra as
// the further indexes, in order.
func compileArgs(triple, python, defaultIndex string, extra []string) []string {
	args := []string{
		"pip", "compile", "-",
		"--python-platform", triple,
		"--python-version", python,
		"--only-binary", ":all:",
		"--index-strategy", "unsafe-best-match",
		"--default-index", defaultIndex,
	}
	for _, x := range extra {
		args = append(args, "--index", x)
	}
	return append(args, "--no-header", "--no-annotate", "--no-cache", "--quiet")
}

// uvEnv is the resolver's whole environment: the agent's PATH, a temporary
// HOME and no uv configuration files.
func uvEnv(home string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "UV_NO_CONFIG=1"}
}

// execRun runs name with args, env and stdin under ctx and returns its
// stdout and stderr. It is the default Options.Run.
func execRun(ctx context.Context, name string, args, env []string, stdin []byte) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.WaitDelay = execWaitDelay
	err = cmd.Run()
	return out.Bytes(), errOut.Bytes(), err
}

// toolNotFound reports whether a run failed because the program does not
// exist (as opposed to running and failing).
func toolNotFound(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

// pin is one line of the resolver's pinned list.
type pin struct {
	name    string // as printed
	version string
}

// pinRe matches a "name==version" line, with optional extras and anything
// after the version (a marker, a continuation) ignored.
var pinRe = regexp.MustCompile(`^([A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?)\s*(?:\[[^\]]*\])?\s*==\s*([^\s;\\]+)`)

// parsePins reads the pinned list from the resolver's stdout. Comments,
// option lines and anything that is not a "name==version" pin are skipped.
func parsePins(out []byte) []pin {
	var pins []pin
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "-") {
			continue
		}
		if m := pinRe.FindStringSubmatch(line); m != nil {
			pins = append(pins, pin{name: m[1], version: m[2]})
		}
	}
	return pins
}
