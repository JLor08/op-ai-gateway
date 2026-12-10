// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package installhelper is `op-ai-server-agent install-helper <cmd>`: the
// Linux build of the agent run inside a WSL distro by the Windows agent
// (wsl.exe -d <distro> -u <runtime_wsl_user> --cd / --exec <helper>
// install-helper <cmd>), so packages can be
// installed into the distro's own file system. It holds no state: the
// ledger, the snapshots and the hash cache stay on the Windows side, which
// passes them in. Every check and removal is the native agent's own code
// (internal/install, internal/pkgfmt), applied to paths the helper computes
// from validated segments strictly inside --root.
//
// stdout carries exactly one JSON object: {"ok":true,...} with exit status
// 0, or {"ok":false,"code":"...","message":"..."} with exit status 1. A
// message is fixed English per code and never holds a path; run-script's
// log is the one free-text field. The wire format is documented with each
// command (commands.go).
package installhelper

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"path"
	"strings"
	"time"
)

// geteuid is os.Geteuid; a package var so a test can act as uid 0.
var geteuid = os.Geteuid

// nativePlatform is install.NativePlatform; a package var so a test can act
// as a helper built for an unknown platform.
var nativePlatform = install.NativePlatform

// command is one helper command: its flags and its body.
type command struct {
	flags func(fs *flag.FlagSet, o *opts)
	run   func(o *opts, stdin io.Reader) (answer, error)
}

// opts are the parsed flags of a command (only those it defines are set).
type opts struct {
	root, job, rel, script, sha string
	index                       int
	size                        int64
	timeout                     time.Duration
	env, entrypoints            multiFlag
	staging                     bool
}

// multiFlag is a repeatable string flag.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func rootFlag(fs *flag.FlagSet, o *opts) { fs.StringVar(&o.root, "root", "", "") }

func jobFlag(fs *flag.FlagSet, o *opts) { fs.StringVar(&o.job, "job", "", "") }

func relFlag(fs *flag.FlagSet, o *opts) { fs.StringVar(&o.rel, "rel", "", "") }

func flagsOf(defs ...func(*flag.FlagSet, *opts)) func(*flag.FlagSet, *opts) {
	return func(fs *flag.FlagSet, o *opts) {
		for _, d := range defs {
			d(fs, o)
		}
	}
}

var commands = map[string]command{
	"version": {flags: flagsOf(), run: cmdVersion},
	"statfs":  {flags: flagsOf(rootFlag), run: cmdStatfs},
	"extract": {flags: flagsOf(rootFlag, jobFlag), run: cmdExtract},
	"model-put": {flags: flagsOf(rootFlag, jobFlag, func(fs *flag.FlagSet, o *opts) {
		fs.IntVar(&o.index, "index", -1, "")
		fs.Int64Var(&o.size, "size", -1, "")
		fs.StringVar(&o.sha, "sha256", "", "")
	}), run: cmdModelPut},
	"assemble": {flags: flagsOf(rootFlag, jobFlag), run: cmdAssemble},
	"rename":   {flags: flagsOf(rootFlag, jobFlag, relFlag), run: cmdRename},
	"run-script": {flags: flagsOf(rootFlag, relFlag, jobFlag, func(fs *flag.FlagSet, o *opts) {
		fs.StringVar(&o.script, "script", "", "")
		fs.DurationVar(&o.timeout, "timeout", 0, "")
		fs.Var(&o.env, "env", "")
	}), run: cmdRunScript},
	"cancel": {flags: flagsOf(rootFlag, jobFlag), run: cmdCancel},
	"seal-snapshot": {flags: flagsOf(rootFlag, relFlag, func(fs *flag.FlagSet, o *opts) {
		fs.Var(&o.entrypoints, "entrypoint", "")
	}), run: cmdSealSnapshot},
	"verify":       {flags: flagsOf(rootFlag, relFlag), run: cmdVerify},
	"probe":        {flags: flagsOf(rootFlag, relFlag, jobFlag), run: cmdProbe},
	"staging-list": {flags: flagsOf(rootFlag), run: cmdStagingList},
	"remove": {flags: flagsOf(rootFlag, relFlag, jobFlag, func(fs *flag.FlagSet, o *opts) {
		fs.BoolVar(&o.staging, "staging", false, "")
	}), run: cmdRemove},
	// mirror-config acts on the user's home, not an install root: --root is
	// parsed only because WSLTarget.Call adds it to every command, and
	// ignored.
	"mirror-config": {flags: flagsOf(rootFlag), run: cmdMirrorConfig},
}

// Main runs `install-helper <args>` and returns the exit status. stdin
// carries a command's header and payload (or, for run-script, a cancel:
// EOF, besides the cancel command); stdout gets the one answer object.
// stderr is not written.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ans, err := dispatch(args, stdin)
	out := answer{}
	status := 0
	if err != nil {
		code := codeOf(err)
		if f, ok := errors.AsType[*failure](err); ok {
			for k, v := range f.extra {
				out[k] = v
			}
		}
		out["ok"], out["code"], out["message"] = false, code, messageFor(code)
		status = 1
	} else {
		for k, v := range ans {
			out[k] = v
		}
		out["ok"] = true
	}
	raw, merr := json.Marshal(out)
	if merr != nil {
		raw, _ = json.Marshal(answer{"ok": false, "code": CodeProtocol, "message": messageFor(CodeProtocol)})
		status = 1
	}
	_, _ = stdout.Write(append(raw, '\n'))
	return status
}

func dispatch(args []string, stdin io.Reader) (answer, error) {
	// As uid 0 nothing but version is even looked at: no command lookup,
	// no flag parsing.
	if (len(args) == 0 || args[0] != "version") && geteuid() == 0 {
		return nil, fail(CodeRootRefused)
	}
	if len(args) == 0 {
		return nil, fail(CodeBadArgs)
	}
	cmd, ok := commands[args[0]]
	if !ok {
		return nil, fail(CodeBadArgs)
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	o := &opts{}
	cmd.flags(fs, o)
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return nil, fail(CodeBadArgs)
	}
	return cmd.run(o, stdin)
}

// checkRoot validates --root: a clean absolute Linux path other than /
// (helper.bad_path), naming an existing directory (helper.root_missing). The
// root itself is followed, like a configured native install dir: it is the
// operator's install_wsl_roots entry. It returns the root opened as an
// os.Root, through which every path below it is reached.
func checkRoot(root string) (*os.Root, error) {
	if !install.LinuxCanonicalAbs(root) || root == "/" {
		return nil, fail(CodeBadPath)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return nil, fail(CodeRootMissing)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, fail(CodeRootMissing)
	}
	return r, nil
}

// checkJob validates --job: a safe segment, the rule the installer applies
// to job ids before it names a staging directory after one.
func checkJob(job string) error {
	if !pkgfmt.ValidSegment(job) {
		return fail(CodeBadPath)
	}
	return nil
}

// checkRel validates --rel: binaries/<name>/<version> or
// models/<category>/<name> (install.ParseWSLPackageRel).
func checkRel(rel string) (kind string, err error) {
	kind, ok := install.ParseWSLPackageRel(rel)
	if !ok {
		return "", fail(CodeBadPath)
	}
	return kind, nil
}

// stagingRel is a job's staging directory inside the root, as natively.
func stagingRel(job string) string { return path.Join(install.StagingDir, job) }

// checkPackageDir requires every component of rel below root to be a real
// directory (install.CheckPackageDirs, the ledger's own check): a link or a
// non-directory is helper.bad_path, a missing one copy.io_failed.
func checkPackageDir(root, rel string) error {
	switch err := install.CheckPackageDirs(root, rel); {
	case err == nil:
		return nil
	case errors.Is(err, install.ErrInstalledUnexpectedFile):
		return fail(CodeBadPath)
	default:
		return fail(install.CodeIOFailed)
	}
}

// realDirsOrAbsent requires every component of rel inside root that exists
// to be a real directory (Lstat through the root, never followed), so a
// MkdirAll that follows does not run through a link. A component that does
// not exist ends the check: MkdirAll creates it and what is below.
func realDirsOrAbsent(root *os.Root, rel string) error {
	cur := ""
	for _, part := range strings.Split(rel, "/") {
		cur = path.Join(cur, part)
		fi, err := root.Lstat(cur)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || !fi.IsDir() {
			return fail(CodeBadPath)
		}
	}
	return nil
}

// makeDirs creates rel inside root (MkdirAll, mode for new directories)
// with every component a real directory before and after.
func makeDirs(root *os.Root, rel string, mode os.FileMode) error {
	if err := realDirsOrAbsent(root, rel); err != nil {
		return err
	}
	if err := root.MkdirAll(rel, mode); err != nil {
		return fail(install.CodeIOFailed)
	}
	return checkPackageDir(root.Name(), rel)
}
