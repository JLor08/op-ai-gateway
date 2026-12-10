// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package mirrorsetup is the root-only `mirror-setup` subcommand: it points
// the host's system-wide Python tools at the local mirror forwarder
// (/etc/pip.conf, /etc/uv/uv.toml) and records what it did in
// /etc/op-ai-mirror/state.json, which the agent's mirror client reads for
// its setup status. A file of the operator's is moved to
// /etc/op-ai-mirror/backup/ first and put back by --remove (or by the next
// run, which always restores what the previous one recorded before it
// applies). It reads no config file and never contacts the network.
package mirrorsetup

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The files mirror-setup manages, as host paths (below Options.Root).
const (
	pipConfPath = "/etc/pip.conf"
	uvTomlPath  = "/etc/uv/uv.toml"
	stateDir    = "/etc/op-ai-mirror"
	statePath   = stateDir + "/state.json"
	backupDir   = stateDir + "/backup"
)

// managedPaths are the only files a state may name (in write order).
var managedPaths = []string{pipConfPath, uvTomlPath}

const (
	stateVersion = 1
	defaultPort  = 7480
	minPort      = 1024
	maxPort      = 65535
	// maxStateBytes bounds the state read.
	maxStateBytes = 64 << 10
	// maxBackupSuffix bounds the numbered backup names tried when a backup
	// of the same file is still there.
	maxBackupSuffix = 99
	stateMode       = 0o644
	stateDirMode    = 0o755
	// backupDirMode keeps the operator's files (an index URL may carry a
	// token) readable by root only.
	backupDirMode = 0o700
	// headBytes is how much of a file is read to find the marker line.
	headBytes = len(clientcfg.Marker) + 1
)

// laterPhaseFlags are the flags of the full mirror-setup that this agent
// version does not implement yet.
var laterPhaseFlags = []string{"apt", "oci", "docker", "exclusive", "apt-ignore-valid-until"}

// Options are the host facts Run works against.
type Options struct {
	// Root is the file system root the host paths are below ("/" in Main).
	Root string
	// Euid is the effective user id (os.Geteuid in Main).
	Euid func() int
	// GOOS is the operating system (runtime.GOOS in Main).
	GOOS string
	// Interface reports whether a network interface exists (docker0).
	Interface func(name string) bool
	// Now is the clock of the state's "at".
	Now func() time.Time
}

// ExitError is a failure with the process exit code Main returns for it: 2
// for a usage error, 1 for everything else.
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string { return e.Msg }

func usageErr(format string, args ...any) error {
	return &ExitError{Code: 2, Msg: "mirror-setup: " + fmt.Sprintf(format, args...)}
}

func failErr(msg string) error { return &ExitError{Code: 1, Msg: msg} }

func opErr(what string, err error) error {
	return &ExitError{Code: 1, Msg: "mirror-setup: " + what + ": " + err.Error()}
}

// Main runs mirror-setup on the real host and returns the exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	err := Run(Options{
		Root: "/",
		Euid: os.Geteuid,
		GOOS: runtime.GOOS,
		Interface: func(name string) bool {
			_, err := net.InterfaceByName(name)
			return err == nil
		},
		Now: time.Now,
	}, args, stdout)
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, err.Error())
	var ee *ExitError
	if errors.As(err, &ee) {
		return ee.Code
	}
	return 1
}

// flags are the parsed command line.
type flags struct {
	port        int
	systemTools bool
	containers  bool
	remove      bool
	pypi        string
	pypiExtra   []string
}

// state is state.json. Paths are host paths (never below Options.Root).
type state struct {
	Version     int         `json:"version"`
	Port        int         `json:"port"`
	SystemTools bool        `json:"system_tools"`
	Containers  bool        `json:"containers"`
	PyPI        string      `json:"pypi"`
	PyPIExtra   []string    `json:"pypi_extra"`
	Files       []fileEntry `json:"files"`
	At          string      `json:"at"`
}

// fileEntry is one file mirror-setup wrote and, when the operator had one
// there, where it was moved to.
type fileEntry struct {
	Path   string `json:"path"`
	Backup string `json:"backup,omitempty"`
}

const usageText = `usage: server-agent mirror-setup [--port N] [--system-tools] [--containers]
                                 [--pypi NAME] [--pypi-extra A,B]
       server-agent mirror-setup --remove

Points the system-wide pip and uv at the local mirror forwarder
(/etc/pip.conf, /etc/uv/uv.toml) and records the setup in
/etc/op-ai-mirror/state.json. Run as root on Linux.
`

// Run is mirror-setup: parse args, check the preconditions, restore what a
// previous run recorded, then apply (or, with --remove, stop there).
func Run(o Options, args []string, stdout io.Writer) error {
	f, err := parseArgs(args, stdout)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case o.GOOS != "linux":
		return failErr("mirror-setup runs on Linux only")
	case o.Euid() != 0:
		return failErr("mirror-setup must run as root (sudo)")
	case f.containers && !o.Interface("docker0"):
		return failErr("docker0 not found; is Docker installed?")
	}
	s := &setup{o: o, out: stdout}
	prev, err := s.readState()
	if err != nil {
		return err
	}
	if prev != nil {
		if err := s.restore(prev); err != nil {
			return err
		}
	}
	if f.remove {
		return s.finishRemove(prev != nil)
	}
	return s.apply(f)
}

// parseArgs parses the command line; a later-phase flag is refused by name
// before anything else.
func parseArgs(args []string, stdout io.Writer) (flags, error) {
	for _, a := range args {
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if slices.Contains(laterPhaseFlags, name) {
			return flags{}, usageErr("--%s is not supported by this agent version", name)
		}
	}
	var f flags
	var extra string
	fs := flag.NewFlagSet("mirror-setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.IntVar(&f.port, "port", defaultPort, "the forwarder's port (mirror_client_port)")
	fs.BoolVar(&f.systemTools, "system-tools", false, "write /etc/pip.conf and /etc/uv/uv.toml")
	fs.BoolVar(&f.containers, "containers", false, "record container access (needs docker0)")
	fs.BoolVar(&f.remove, "remove", false, "restore the backups and remove the setup")
	fs.StringVar(&f.pypi, "pypi", "pypi", "the profile's primary pypi source")
	fs.StringVar(&extra, "pypi-extra", "", "the profile's extra pypi sources, comma-separated, in profile order")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usageText)
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return flags{}, err
		}
		return flags{}, usageErr("%v", err)
	}
	if fs.NArg() > 0 {
		return flags{}, usageErr("unexpected argument %q", fs.Arg(0))
	}
	if f.remove {
		only := true
		fs.Visit(func(fl *flag.Flag) { only = only && fl.Name == "remove" })
		if !only {
			return flags{}, usageErr("--remove takes no other flags")
		}
		return f, nil
	}
	if f.port < minPort || f.port > maxPort {
		return flags{}, usageErr("--port must be between %d and %d", minPort, maxPort)
	}
	if !clientcfg.ValidSourceName(f.pypi) {
		return flags{}, usageErr("--pypi %q is not a valid source name", f.pypi)
	}
	f.pypiExtra = []string{}
	if extra != "" {
		for name := range strings.SplitSeq(extra, ",") {
			switch {
			case !clientcfg.ValidSourceName(name):
				return flags{}, usageErr("--pypi-extra %q is not a valid source name", name)
			case name == f.pypi || slices.Contains(f.pypiExtra, name):
				return flags{}, usageErr("--pypi-extra names %q twice", name)
			}
			f.pypiExtra = append(f.pypiExtra, name)
		}
	}
	return f, nil
}

// setup is one run against Options.Root.
type setup struct {
	o   Options
	out io.Writer
}

// abs is the real path of a host path.
func (s *setup) abs(hostPath string) string {
	return filepath.Join(s.o.Root, filepath.FromSlash(hostPath))
}

func (s *setup) say(format string, args ...any) { fmt.Fprintf(s.out, format+"\n", args...) }

// readState reads the previous state: nil without one; an unreadable or
// foreign state is an error (nothing is touched then).
func (s *setup) readState() (*state, error) {
	f, err := os.Open(s.abs(statePath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, opErr("read the setup state", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err != nil {
		return nil, opErr("read the setup state", err)
	}
	var st state
	if len(raw) > maxStateBytes || json.Unmarshal(raw, &st) != nil || st.Version != stateVersion {
		return nil, failErr("mirror-setup: " + statePath + " is not a setup state of this agent; move it away to start over")
	}
	for _, e := range st.Files {
		if !validEntry(e) {
			return nil, failErr("mirror-setup: " + statePath + " names a file mirror-setup does not manage; move it away to start over")
		}
	}
	return &st, nil
}

// validEntry accepts only the managed paths and backups directly below the
// backup directory.
func validEntry(e fileEntry) bool {
	if !slices.Contains(managedPaths, e.Path) {
		return false
	}
	if e.Backup == "" {
		return true
	}
	dir, name := path.Split(e.Backup)
	return dir == backupDir+"/" && name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `\`)
}

// restore puts back what prev recorded: each managed file is removed and
// its backup returned. A file the operator took over (marker line removed)
// stays, and so does its backup. Entries that fail stay recorded in the
// state, so a later run retries them.
func (s *setup) restore(prev *state) error {
	var left []fileEntry
	var errs []error
	for _, e := range prev.Files {
		if err := s.restoreFile(e); err != nil {
			left = append(left, e)
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	prev.Files = left
	if err := s.writeState(prev); err != nil {
		errs = append(errs, err)
	}
	return opErr("restore the previous setup", errors.Join(errs...))
}

func (s *setup) restoreFile(e fileEntry) error {
	st, err := clientcfg.RemoveManaged(s.abs(e.Path))
	if err != nil {
		return err
	}
	if st == clientcfg.StateUserOwned {
		if e.Backup != "" {
			s.say("kept %s (no longer managed); the earlier file stays at %s", e.Path, e.Backup)
		} else {
			s.say("kept %s (no longer managed)", e.Path)
		}
		return nil
	}
	if e.Backup == "" {
		s.say("removed %s", e.Path)
		return nil
	}
	return s.putBack(e)
}

// putBack returns a backup to its path, which RemoveManaged just emptied:
// a hard link, which never replaces a file that appeared meanwhile, then
// the backup name goes; where links are not supported, a rename after a
// last check. The bytes, mode and owner are the backup's own.
func (s *setup) putBack(e fileEntry) error {
	bk, dst := s.abs(e.Backup), s.abs(e.Path)
	err := os.Link(bk, dst)
	switch {
	case err == nil:
		if err := os.Remove(bk); err != nil {
			return err
		}
	case errors.Is(err, os.ErrExist):
		s.say("kept %s (it reappeared); the earlier file stays at %s", e.Path, e.Backup)
		return nil
	default:
		if _, serr := os.Lstat(bk); errors.Is(serr, os.ErrNotExist) {
			s.say("removed %s; its backup %s is gone", e.Path, e.Backup)
			return nil
		}
		if _, lerr := os.Lstat(dst); !errors.Is(lerr, os.ErrNotExist) {
			s.say("kept %s (it reappeared); the earlier file stays at %s", e.Path, e.Backup)
			return nil
		}
		if err := os.Rename(bk, dst); err != nil {
			return err
		}
	}
	s.say("restored %s", e.Path)
	return nil
}

// finishRemove removes the state (and the setup directories when empty).
func (s *setup) finishRemove(had bool) error {
	if !had {
		s.say("mirror-setup: nothing to remove")
		return nil
	}
	if err := os.Remove(s.abs(statePath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return opErr("remove the setup state", err)
	}
	// Kept backups keep their directory.
	_ = os.Remove(s.abs(backupDir))
	_ = os.Remove(s.abs(stateDir))
	s.say("mirror-setup: removed")
	return nil
}

// apply writes the system files (with --system-tools) and the state. A
// failure after a change still records what was done, so --remove can undo
// it.
func (s *setup) apply(f flags) error {
	st := &state{
		Version: stateVersion, Port: f.port, SystemTools: f.systemTools, Containers: f.containers,
		PyPI: f.pypi, PyPIExtra: f.pypiExtra, Files: []fileEntry{},
		At: s.o.Now().UTC().Format(time.RFC3339),
	}
	var applyErr error
	if f.systemTools {
		profile := clientcfg.Profile{Host: "127.0.0.1", Port: f.port, PyPI: []clientcfg.PySource{{Name: f.pypi, Primary: true}}}
		for _, name := range f.pypiExtra {
			profile.PyPI = append(profile.PyPI, clientcfg.PySource{Name: name})
		}
		contents := map[string][]byte{pipConfPath: clientcfg.PipConf(profile), uvTomlPath: clientcfg.UVToml(profile)}
		for _, p := range managedPaths {
			e, err := s.writeManaged(p, contents[p])
			if e != nil {
				st.Files = append(st.Files, *e)
			}
			if err != nil {
				applyErr = opErr("write "+p, err)
				break
			}
		}
	}
	if err := s.writeState(st); err != nil {
		return errors.Join(applyErr, opErr("write the setup state", err))
	}
	if applyErr != nil {
		return applyErr
	}
	s.say("mirror-setup: done (port %d)", f.port)
	return nil
}

// writeManaged writes one system file. An operator's file there (anything
// but the agent's own: no marker line, or a link) is moved to the backup
// directory first. The returned entry is non-nil once something changed.
func (s *setup) writeManaged(hostPath string, content []byte) (*fileEntry, error) {
	e := &fileEntry{Path: hostPath}
	dst := s.abs(hostPath)
	fi, err := os.Lstat(dst)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	case fi.Mode().IsRegular() && ownFile(dst):
	case fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0:
		bk, err := s.backup(hostPath)
		if err != nil {
			return nil, err
		}
		e.Backup = bk
		s.say("moved %s to %s", hostPath, bk)
	default:
		return nil, errors.New("not a regular file")
	}
	st, err := clientcfg.WriteManaged(dst, content)
	if err != nil {
		return entryIfBackedUp(e), err
	}
	if st == clientcfg.StateUserOwned {
		return entryIfBackedUp(e), errors.New("the file changed while it was written")
	}
	s.say("wrote %s", hostPath)
	return e, nil
}

func entryIfBackedUp(e *fileEntry) *fileEntry {
	if e.Backup == "" {
		return nil
	}
	return e
}

// ownFile reports whether the regular file at p starts with the marker line.
func ownFile(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, headBytes)
	n, _ := io.ReadFull(f, head)
	return clientcfg.Managed(head[:n])
}

// backup moves the file at hostPath into the backup directory under its
// base name, or a numbered one while an earlier backup of it is kept, and
// returns the backup's host path.
func (s *setup) backup(hostPath string) (string, error) {
	if err := os.MkdirAll(s.abs(stateDir), stateDirMode); err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.abs(backupDir), backupDirMode); err != nil {
		return "", err
	}
	base := path.Base(hostPath)
	for i := 0; i <= maxBackupSuffix; i++ {
		name := base
		if i > 0 {
			name += "." + strconv.Itoa(i)
		}
		bk := backupDir + "/" + name
		if _, err := os.Lstat(s.abs(bk)); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.Rename(s.abs(hostPath), s.abs(bk)); err != nil {
			return "", err
		}
		return bk, nil
	}
	return "", errors.New("too many kept backups in " + backupDir)
}

// writeState writes state.json atomically, mode 0644 (the agent reads it
// as its own user).
func (s *setup) writeState(st *state) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	dir := s.abs(stateDir)
	if err := os.MkdirAll(dir, stateDirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state.json.tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	_, werr := tmp.Write(raw)
	serr := tmp.Sync()
	if err := errors.Join(werr, serr, tmp.Close()); err != nil {
		return err
	}
	if err := os.Chmod(name, stateMode); err != nil {
		return err
	}
	return os.Rename(name, s.abs(statePath))
}
