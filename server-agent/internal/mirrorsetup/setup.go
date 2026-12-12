// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package mirrorsetup is the root-only `mirror-setup` subcommand: it points
// the host's system-wide Python tools at the local mirror forwarder
// (/etc/pip.conf, /etc/uv/uv.toml), apt at its apt sources
// (/etc/apt/sources.list.d/op-ai-mirror.sources, the originals optionally
// disabled in place) and the Docker daemon at its Docker Hub source
// (/etc/docker/daemon.json), and records what it did in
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
	"net/netip"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The files mirror-setup manages, as host paths (below Options.Root).
const (
	pipConfPath     = "/etc/pip.conf"
	uvTomlPath      = "/etc/uv/uv.toml"
	environmentPath = "/etc/environment"
	stateDir        = "/etc/op-ai-mirror"
	statePath       = stateDir + "/state.json"
	backupDir       = stateDir + "/backup"
)

// managedPaths are the only files a state may name (in write order).
var managedPaths = []string{pipConfPath, uvTomlPath, aptSourcesPath}

// pypiPaths are the files of a pypi source (--system-tools), in write order.
var pypiPaths = []string{pipConfPath, uvTomlPath}

// trackedDirs are the system directories whose creation a state records
// (and the only ones it may name): /etc itself is never mirror-setup's.
var trackedDirs = []string{path.Dir(uvTomlPath), aptSourcesDir, dockerDir}

const (
	// stateVersion is a state without the /etc/environment block;
	// stateVersionEnv one that records it (Environment set). An agent
	// before the block reads only version 1, so it refuses a state it
	// would restore only half of (the files, not the block) instead.
	stateVersion    = 1
	stateVersionEnv = 2
	// stateVersionV3 is a state that records Apt, OCI, Docker or
	// DockerFile: an agent before them would restore only part of it.
	stateVersionV3 = 3
	defaultPort    = 7480
	minPort        = 1024
	maxPort        = 65535
	// maxStateBytes bounds the state read.
	maxStateBytes = 64 << 10
	// maxBackupSuffix bounds the numbered backup names tried when a backup
	// of the same file is still there.
	maxBackupSuffix = 99
	stateMode       = 0o644
	stateDirMode    = 0o755
	// systemDirMode is the mode of a directory created for a system file
	// (/etc/uv): every user's pip and uv read below it.
	systemDirMode = 0o755
	// backupDirMode keeps the operator's files (an index URL may carry a
	// token) readable by root only.
	backupDirMode = 0o700
)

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
	// InterfaceAddr is a network interface's IPv4 address (docker0's, for
	// the insecure-registries entries of --containers).
	InterfaceAddr func(name string) (netip.Addr, bool)
	// Now is the clock of the state's "at".
	Now func() time.Time
}

// msgPrefix starts every message mirror-setup prints.
const msgPrefix = "mirror-setup: "

// ExitError is a failure with the process exit code Main returns for it: 2
// for a usage error, 1 for everything else.
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string { return e.Msg }

func usageErr(format string, args ...any) error {
	return &ExitError{Code: 2, Msg: msgPrefix + fmt.Sprintf(format, args...)}
}

func failErr(msg string) error { return &ExitError{Code: 1, Msg: msg} }

// writeStateWhat is the opErr subject of a failed state write.
const writeStateWhat = "write the setup state"

func opErr(what string, err error) error {
	return &ExitError{Code: 1, Msg: msgPrefix + what + ": " + err.Error()}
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
		InterfaceAddr: interfaceIPv4,
		Now:           time.Now,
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

// interfaceIPv4 is the first IPv4 address of the network interface name.
func interfaceIPv4(name string) (netip.Addr, bool) {
	ifc, err := net.InterfaceByName(name)
	if err != nil {
		return netip.Addr{}, false
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return netip.Addr{}, false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP.To4()); ok {
				return ip, true
			}
		}
	}
	return netip.Addr{}, false
}

// flags are the parsed command line.
type flags struct {
	port        int
	systemTools bool
	containers  bool
	remove      bool
	pypi        string
	pypiExtra   []string
	hf          string
	noPyPI      bool
	// apt are the --apt sources in the order given; exclusive and
	// aptIgnoreValidUntil each need one.
	apt                 []aptSource
	exclusive           bool
	aptIgnoreValidUntil bool
	// oci are the --oci sources in the order given; docker is the one of
	// them that is Docker Hub's (--docker).
	oci    []ociPort
	docker string
}

// state is state.json. Paths are host paths (never below Options.Root).
type state struct {
	Version     int         `json:"version"`
	Port        int         `json:"port"`
	SystemTools bool        `json:"system_tools"`
	Containers  bool        `json:"containers"`
	PyPI        string      `json:"pypi"`
	PyPIExtra   []string    `json:"pypi_extra"`
	HF          string      `json:"hf,omitempty"`
	Files       []fileEntry `json:"files"`
	// Environment is the /etc/environment block of --hf (absent without
	// one).
	Environment *envEntry `json:"environment,omitempty"`
	// CreatedDirs are the system directories mirror-setup created for its
	// files (of trackedDirs: /etc/uv, /etc/apt/sources.list.d, /etc/docker),
	// removed again when empty on restore. Absent in
	// states of earlier runs.
	CreatedDirs []string `json:"created_dirs,omitempty"`
	// Apt is the --apt record (absent without --apt).
	Apt *aptState `json:"apt,omitempty"`
	// OCI are the --oci sources and Docker the --docker one, recorded with
	// or without a daemon.json change; DockerFile is the daemon.json change
	// (absent without one).
	OCI        []ociPort    `json:"oci,omitempty"`
	Docker     string       `json:"docker,omitempty"`
	DockerFile *dockerState `json:"docker_file,omitempty"`
	// Incomplete marks a state whose description (port, flags, sources) the
	// host does not fully have: every state written while a run is under
	// way -- restore's journal before its first change, a failed restore's
	// remaining entries, each of apply's journal writes, the final state of
	// a failed apply -- carries it, and only the final state of a
	// successful apply goes without it. So a run that failed or was killed
	// part way never reads as set up: the agent's setup status reads such a
	// state as outdated, never current, whatever its description says. An
	// older agent ignores the field (a plain json.Unmarshal), so it needs no
	// new state version.
	Incomplete bool   `json:"incomplete,omitempty"`
	At         string `json:"at"`
}

// fileEntry is one file mirror-setup wrote and, when the operator had one
// there, where it was moved to.
type fileEntry struct {
	Path   string `json:"path"`
	Backup string `json:"backup,omitempty"`
}

// envEntry is the /etc/environment change of --hf: the backup of the file
// (empty when there was none) made before the block was appended.
type envEntry struct {
	Backup string `json:"backup,omitempty"`
	// Created is set when mirror-setup created the file; restore deletes it
	// again when nothing else is left in it.
	Created bool `json:"created,omitempty"`
	// NewlineAdded is set when the file lacked a final newline and one was
	// added before the block; restore takes it away again.
	NewlineAdded bool `json:"newline_added,omitempty"`
}

const usageText = `usage: server-agent mirror-setup [--port N] [--system-tools] [--containers]
                                 [--pypi NAME] [--pypi-extra A,B] [--no-pypi]
                                 [--hf NAME] [--apt NAME=URL[,NAME=URL]]...
                                 [--exclusive] [--apt-ignore-valid-until]
                                 [--oci NAME=PORT[,NAME=PORT]]... [--docker NAME]
       server-agent mirror-setup --remove

Points the system-wide pip and uv at the local mirror forwarder
(/etc/pip.conf, /etc/uv/uv.toml; not with --no-pypi) and, with --hf and
--system-tools, HF_ENDPOINT at its Hugging Face source (a block in
/etc/environment). Each --apt source (NAME the profile's apt source, URL
its upstream) gets a twin of every host apt entry for URL in
/etc/apt/sources.list.d/op-ai-mirror.sources; --exclusive disables those
entries in place, --apt-ignore-valid-until adds Check-Valid-Until: no to
the twins. Each --oci source (NAME the profile's oci source, PORT its
forwarder port) is recorded; --docker NAME, the Docker Hub source among
them, prepends http://127.0.0.1:PORT to registry-mirrors in
/etc/docker/daemon.json, and --containers adds every --oci port on
docker0's address to insecure-registries (restart Docker afterwards). The
setup is recorded in /etc/op-ai-mirror/state.json, and --remove restores
every file. Run as root on Linux.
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
	bridge, err := checkHost(o, f)
	if err != nil {
		return err
	}
	s := &setup{o: o, out: stdout, bridge: bridge}
	s.daemonBefore = s.daemonSnapshot()
	// Backups may carry index tokens: the directory is root-only on every
	// run, whatever happened to it in between.
	if s.exists(backupDir) {
		if _, err := s.ensureDir(backupDir, backupDirMode, true); err != nil {
			return opErr("secure the backup directory", err)
		}
	}
	prev, err := s.readState()
	if err != nil {
		return err
	}
	s.keptDocker = s.keptDockerRecord(prev, f)
	if prev != nil {
		if err := s.restore(prev); err != nil {
			s.sayDockerRestart(false)
			return err
		}
	}
	if f.remove {
		return s.finishRemove(prev != nil)
	}
	return s.apply(f)
}

// checkHost checks the host preconditions and returns docker0's IPv4
// address when --containers with --oci needs it.
func checkHost(o Options, f flags) (netip.Addr, error) {
	switch {
	case o.GOOS != "linux":
		return netip.Addr{}, failErr("mirror-setup runs on Linux only")
	case o.Euid() != 0:
		return netip.Addr{}, failErr("mirror-setup must run as root (sudo)")
	case f.containers && !o.Interface("docker0"):
		return netip.Addr{}, failErr("docker0 not found; is Docker installed?")
	case !f.containers || len(f.oci) == 0:
		return netip.Addr{}, nil
	}
	addr, ok := o.InterfaceAddr("docker0")
	if !ok || !addr.Is4() {
		return netip.Addr{}, failErr("docker0 has no IPv4 address; is Docker running?")
	}
	return addr, nil
}

// rawFlags are the flag values validated after parsing.
type rawFlags struct {
	extra    string
	apt, oci listValues
}

// newFlagSet defines the flags into f and r.
func newFlagSet(f *flags, r *rawFlags) *flag.FlagSet {
	fs := flag.NewFlagSet("mirror-setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.IntVar(&f.port, "port", defaultPort, "the forwarder's port (mirror_client_port)")
	fs.BoolVar(&f.systemTools, "system-tools", false, "write /etc/pip.conf and /etc/uv/uv.toml")
	fs.BoolVar(&f.containers, "containers", false, "record container access (needs docker0); with --oci, insecure-registries in daemon.json")
	fs.BoolVar(&f.remove, "remove", false, "restore the backups and remove the setup")
	fs.StringVar(&f.pypi, "pypi", "pypi", "the profile's primary pypi source")
	fs.StringVar(&r.extra, "pypi-extra", "", "the profile's extra pypi sources, comma-separated, in profile order")
	fs.BoolVar(&f.noPyPI, "no-pypi", false, "set up no pypi source (no pip.conf, no uv.toml)")
	fs.StringVar(&f.hf, "hf", "", "the profile's Hugging Face source (HF_ENDPOINT in /etc/environment)")
	fs.Var(&r.apt, "apt", "an apt source and its upstream URL, NAME=URL (repeatable, comma-separated, at most 16)")
	fs.BoolVar(&f.exclusive, "exclusive", false, "disable the host's apt entries the --apt sources mirror")
	fs.BoolVar(&f.aptIgnoreValidUntil, "apt-ignore-valid-until", false, "add Check-Valid-Until: no to the mirror's apt entries")
	fs.Var(&r.oci, "oci", "an oci source and its forwarder port, NAME=PORT (repeatable, comma-separated, at most 16)")
	fs.StringVar(&f.docker, "docker", "", "the --oci source that is Docker Hub's (registry-mirrors in /etc/docker/daemon.json)")
	return fs
}

// parseArgs parses the command line.
func parseArgs(args []string, stdout io.Writer) (flags, error) {
	var f flags
	var r rawFlags
	fs := newFlagSet(&f, &r)
	if err := parseFlagSet(fs, args, stdout); err != nil {
		return flags{}, err
	}
	if f.remove {
		only := true
		fs.Visit(func(fl *flag.Flag) { only = only && fl.Name == "remove" })
		if !only {
			return flags{}, usageErr("--remove takes no other flags")
		}
		return f, nil
	}
	if f.noPyPI {
		explicit := false
		fs.Visit(func(fl *flag.Flag) { explicit = explicit || fl.Name == "pypi" || fl.Name == "pypi-extra" })
		if explicit {
			return flags{}, usageErr("--no-pypi cannot be combined with --pypi or --pypi-extra")
		}
	}
	if err := f.validate(r.extra); err != nil {
		return flags{}, err
	}
	if err := f.validateApt(r.apt); err != nil {
		return flags{}, err
	}
	if err := f.validateOCI(r.oci); err != nil {
		return flags{}, err
	}
	return f, nil
}

// parseFlagSet parses args into fs. -h prints the usage to stdout and
// returns flag.ErrHelp; a stray positional argument is a usage error.
func parseFlagSet(fs *flag.FlagSet, args []string, stdout io.Writer) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usageText)
			fs.SetOutput(stdout)
			fs.PrintDefaults()
			return err
		}
		return usageErr("%v", err)
	}
	if fs.NArg() > 0 {
		return usageErr("unexpected argument %q", fs.Arg(0))
	}
	return nil
}

// validate checks the values of a setup (not a removal) and fills pypiExtra
// from the comma-separated extra.
func (f *flags) validate(extra string) error {
	if f.port < minPort || f.port > maxPort {
		return usageErr("--port must be between %d and %d", minPort, maxPort)
	}
	if f.hf != "" && !clientcfg.ValidSourceName(f.hf) {
		return usageErr("--hf %q is not a valid source name", f.hf)
	}
	f.pypiExtra = []string{}
	if f.noPyPI {
		f.pypi = ""
		return nil
	}
	if !clientcfg.ValidSourceName(f.pypi) {
		return usageErr("--pypi %q is not a valid source name", f.pypi)
	}
	if extra == "" {
		return nil
	}
	for name := range strings.SplitSeq(extra, ",") {
		switch {
		case !clientcfg.ValidSourceName(name):
			return usageErr("--pypi-extra %q is not a valid source name", name)
		case name == f.pypi || slices.Contains(f.pypiExtra, name):
			return usageErr("--pypi-extra names %q twice", name)
		}
		f.pypiExtra = append(f.pypiExtra, name)
	}
	return nil
}

// setup is one run against Options.Root.
type setup struct {
	o   Options
	out io.Writer
	// bridge is docker0's IPv4 address (only with --containers and --oci).
	bridge netip.Addr
	// daemonBefore is daemon.json as the run found it, before its restore;
	// daemonWritten is set when the run wrote or removed it
	// (sayDockerRestart).
	daemonBefore  daemonSnap
	daemonWritten bool
	// keptDocker is the previous run's daemon.json record this run carries
	// over unchanged (keptDockerRecord); nil otherwise.
	keptDocker *dockerState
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
	if len(raw) > maxStateBytes || json.Unmarshal(raw, &st) != nil || st.Version < stateVersion || st.Version > stateVersionV3 {
		return nil, failErr(msgPrefix + statePath + " is not a setup state of this agent; move it away to start over")
	}
	if err := st.validate(); err != nil {
		return nil, err
	}
	return &st, nil
}

// validate refuses a state naming anything mirror-setup does not manage:
// every path a restore would touch is checked before it starts.
func (st *state) validate() error {
	foreign := func(what string) error {
		return failErr(msgPrefix + statePath + " names " + what + " mirror-setup does not manage; move it away to start over")
	}
	for _, e := range st.Files {
		if !validEntry(e) {
			return foreign("a file")
		}
	}
	if st.Environment != nil && !validEnvironmentBackup(st.Environment.Backup) {
		return foreign("a backup")
	}
	for _, d := range st.CreatedDirs {
		if !slices.Contains(trackedDirs, d) {
			return foreign("a directory")
		}
	}
	if !validAptState(st.Apt) {
		return foreign("an apt file or backup")
	}
	if !validDockerState(st.DockerFile) {
		return foreign("a Docker key or backup")
	}
	return nil
}

// validEntry accepts only the managed paths and backups directly below the
// backup directory.
func validEntry(e fileEntry) bool {
	if !slices.Contains(managedPaths, e.Path) {
		return false
	}
	return validBackup(e.Backup)
}

// validBackup accepts "" (no backup) and a name directly below the backup
// directory.
func validBackup(backup string) bool {
	if backup == "" {
		return true
	}
	dir, name := path.Split(backup)
	return dir == backupDir+"/" && name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `\`)
}

// restore puts back what prev recorded: each managed file is removed and
// its backup returned. Because every entry is journaled before its change
// (apply), an entry may describe a change that never happened: a backup
// that was never made (the operator's file is still in place and stays), or
// a managed file that was never written (the backup is simply returned). A
// file the operator took over (marker line removed) stays, and so does its
// backup. Entries that fail stay recorded in the state, so a later run
// retries them.
//
// The originals --exclusive disabled are re-enabled first, and the apt twin
// (op-ai-mirror.sources) is removed only once none is left disabled: a
// failed re-enable (a full disk, a read-only remount) keeps the twin, so
// the host's apt never loses the mirrored repositories (apply's order in
// reverse: a failure leaves duplicates, which apt tolerates, never a gap).
//
// What can be refused before anything changes is checked first
// (checkRestore): a daemon.json that is no longer a plain JSON object fails
// the run with no file and no state touched, instead of after the twin,
// the files and the /etc/environment block are already gone. Then, before
// the first change, the state is journaled with Incomplete set, so a run
// killed part way reads outdated rather than current; a failure part way
// (an I/O error) writes the remaining entries, still Incomplete.
func (s *setup) restore(prev *state) error {
	if err := s.checkRestore(prev); err != nil {
		return opErr("restore the previous setup", err)
	}
	if !prev.Incomplete {
		prev.Incomplete = true
		if err := s.writeState(prev, false); err != nil {
			return opErr(writeStateWhat, err)
		}
	}
	var errs []error
	if prev.Apt != nil {
		errs = append(errs, s.restoreApt(prev.Apt)...)
	}
	keepTwin := prev.Apt != nil && len(prev.Apt.Disabled) > 0
	var left []fileEntry
	for _, e := range prev.Files {
		if keepTwin && e.Path == aptSourcesPath {
			left = append(left, e)
			continue
		}
		if err := s.restoreFile(e); err != nil {
			left = append(left, e)
			errs = append(errs, err)
		}
	}
	if prev.Environment != nil {
		if err := s.restoreEnvironment(*prev.Environment); err != nil {
			errs = append(errs, err)
		} else {
			prev.Environment = nil
		}
	}
	if err := s.restoreDocker(prev); err != nil {
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		s.removeCreatedDirs(prev.CreatedDirs)
		return nil
	}
	prev.Files = left
	if err := s.writeState(prev, true); err != nil {
		errs = append(errs, err)
	}
	return opErr("restore the previous setup", errors.Join(errs...))
}

// checkRestore checks, before restore changes anything, the preconditions
// a restore step would otherwise only find part way: the paths are
// validated already (state.validate, when the state is read), and the one
// content a step refuses is daemon.json's (restoreDocker needs a plain JSON
// object, daemonToStrip). The other steps refuse no content: a file without
// its marker or block is left alone, not an error.
func (s *setup) checkRestore(prev *state) error {
	if prev.DockerFile == nil || prev.DockerFile == s.keptDocker {
		return nil
	}
	if _, _, err := s.daemonToStrip(); err != nil {
		return fmt.Errorf("%w; nothing was changed: repair it and run again", err)
	}
	return nil
}

// removeCreatedDirs removes the directories a run created, each only when
// empty (a file the operator put there keeps it, and it is no longer
// tracked).
//
// Only a real directory is removed: anything else there now (an operator's
// symlink to a directory of their own, a file) is theirs and stays. Either
// way the entry leaves the state with the restore.
func (s *setup) removeCreatedDirs(dirs []string) {
	for _, d := range dirs {
		p := s.abs(d)
		fi, err := os.Lstat(p)
		switch {
		case errors.Is(err, os.ErrNotExist):
			continue
		case err != nil:
			s.say("kept %s: %v", d, err)
			continue
		case !fi.IsDir():
			s.say("kept %s (no longer the directory mirror-setup created)", d)
			continue
		}
		err = os.Remove(p)
		switch {
		case err == nil:
			s.say("removed %s", d)
		case errors.Is(err, os.ErrNotExist):
		case errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, os.ErrExist):
			s.say("kept %s (not empty)", d)
		default:
			s.say("kept %s: %v", d, err)
		}
	}
}

func (s *setup) restoreFile(e fileEntry) error {
	st, err := clientcfg.RemoveManaged(s.abs(e.Path))
	if err != nil {
		return err
	}
	switch {
	case st == clientcfg.StateUserOwned && e.Backup != "" && s.exists(e.Backup):
		s.say("kept %s (no longer managed); the earlier file stays at %s", e.Path, e.Backup)
		return nil
	case st == clientcfg.StateUserOwned:
		s.say("kept %s (not managed)", e.Path)
		return nil
	case e.Backup == "":
		s.say("removed %s", e.Path)
		return nil
	}
	return s.putBack(e)
}

// exists reports whether something (a link included) is at hostPath.
func (s *setup) exists(hostPath string) bool {
	_, err := os.Lstat(s.abs(hostPath))
	return err == nil
}

// linkFile is os.Link; a test replaces it to take the rename fallback.
var linkFile = os.Link

// putBack returns a backup to its path, which RemoveManaged just emptied,
// never replacing a file that appeared there meanwhile: a link backup is
// recreated (os.Symlink fails on an existing path), a file is hard-linked
// back; then the backup name goes. Where hard links are not supported it
// falls back to a rename after a last check. A file keeps the backup's
// bytes, mode and owner (it is the same inode); a recreated link gets the
// backup link's owner back (lchownAs, unix).
func (s *setup) putBack(e fileEntry) error {
	bk, dst := s.abs(e.Backup), s.abs(e.Path)
	fi, err := os.Lstat(bk)
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.say("removed %s; its backup %s is gone", e.Path, e.Backup)
		return nil
	case err != nil:
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(bk)
		if err != nil {
			return err
		}
		if err := os.Symlink(target, dst); err != nil {
			return s.afterPutBack(e, bk, err)
		}
		if err := lchownAs(dst, fi); err != nil {
			s.say("warning: restored link %s is owned by root, not by its original owner: %v", e.Path, err)
		}
		return s.afterPutBack(e, bk, nil)
	}
	err = linkFile(bk, dst)
	if err != nil && !errors.Is(err, os.ErrExist) {
		if _, lerr := os.Lstat(dst); !errors.Is(lerr, os.ErrNotExist) {
			return s.afterPutBack(e, bk, os.ErrExist)
		}
		if err := os.Rename(bk, dst); err != nil {
			return err
		}
		s.say("restored %s", e.Path)
		return nil
	}
	return s.afterPutBack(e, bk, err)
}

// afterPutBack finishes putBack after the link or symlink call returned err.
func (s *setup) afterPutBack(e fileEntry, bk string, err error) error {
	switch {
	case errors.Is(err, os.ErrExist):
		s.say("kept %s (it reappeared); the earlier file stays at %s", e.Path, e.Backup)
		return nil
	case err != nil:
		return err
	}
	if err := os.Remove(bk); err != nil {
		return err
	}
	s.say("restored %s", e.Path)
	return nil
}

// finishRemove removes the state (and the setup directories when empty).
func (s *setup) finishRemove(had bool) error {
	if !had {
		s.say(msgPrefix + "nothing to remove")
		return nil
	}
	if err := os.Remove(s.abs(statePath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return opErr("remove the setup state", err)
	}
	// Kept backups keep their directory.
	_ = os.Remove(s.abs(backupDir))
	_ = os.Remove(s.abs(stateDir))
	s.sayDockerRestart(false)
	s.say(msgPrefix + "removed")
	return nil
}

// apply writes the system files (with --system-tools) and the final state.
// Each file is journaled in the state before it is touched (writeManaged),
// so whatever happens afterwards -- a failed write, a failed final state, a
// killed process -- the state names every change and --remove (or the next
// run) can undo it. Every journal write carries Incomplete, and so does the
// final state when a change failed: only a successful apply clears it.
func (s *setup) apply(f flags) error {
	st := &state{
		Version: stateVersion, Port: f.port, SystemTools: f.systemTools, Containers: f.containers,
		PyPI: f.pypi, PyPIExtra: f.pypiExtra, HF: f.hf, Files: []fileEntry{},
		OCI: f.oci, Docker: f.docker, Incomplete: true,
		// Journaled from the first state write on: the entries stay in
		// daemon.json throughout.
		DockerFile: s.keptDocker,
		At:         s.o.Now().UTC().Format(time.RFC3339),
	}
	if len(f.apt) > 0 {
		st.Apt = &aptState{Requested: f.apt}
	}
	err := s.applyChanges(st, f)
	st.Incomplete = err != nil
	if serr := s.writeState(st, true); serr != nil {
		err = errors.Join(err, opErr(writeStateWhat, serr))
	}
	// A changed daemon.json needs the restart whatever failed after it.
	s.sayDockerRestart(st.DockerFile != nil)
	if err != nil {
		return err
	}
	s.say(msgPrefix+"done (port %d)", f.port)
	return nil
}

// applyChanges writes the system files (--system-tools), then the apt
// sources (--apt), then daemon.json (--docker, --containers with --oci).
func (s *setup) applyChanges(st *state, f flags) error {
	if f.systemTools {
		if err := s.applySystemTools(st, f); err != nil {
			return err
		}
	}
	if st.Apt != nil {
		if err := s.applyApt(st, f); err != nil {
			return err
		}
	}
	return s.applyDocker(st, f)
}

// applySystemTools writes pip.conf and uv.toml (only with a pypi source)
// and the /etc/environment block (only with --hf).
func (s *setup) applySystemTools(st *state, f flags) error {
	if f.pypi != "" {
		profile := clientcfg.Profile{Host: "127.0.0.1", Port: f.port, PyPI: []clientcfg.PySource{{Name: f.pypi, Primary: true}}}
		for _, name := range f.pypiExtra {
			profile.PyPI = append(profile.PyPI, clientcfg.PySource{Name: name})
		}
		contents := map[string][]byte{pipConfPath: clientcfg.PipConf(profile), uvTomlPath: clientcfg.UVToml(profile)}
		for _, p := range pypiPaths {
			if err := s.writeManaged(st, p, contents[p]); err != nil {
				return opErr("write "+p, err)
			}
		}
	}
	if f.hf != "" {
		if err := s.writeEnvironment(st, f); err != nil {
			return opErr("write "+environmentPath, err)
		}
	}
	return nil
}

// writeManaged writes one system file. An operator's file there (anything
// but the agent's own: no marker line, or a link) is moved to the backup
// directory first. The entry -- with the backup it is about to make -- is
// appended to st and journaled before anything at the path changes; an
// entry whose change did not happen is dropped again.
func (s *setup) writeManaged(st *state, hostPath string, content []byte) error {
	dst := s.abs(hostPath)
	e := fileEntry{Path: hostPath}
	var err error
	if e.Backup, err = s.planBackup(hostPath, dst); err != nil {
		return err
	}
	created, err := s.ensureDir(path.Dir(hostPath), systemDirMode, false)
	if err != nil {
		return err
	}
	st.trackCreated(created)
	if hostPath != aptSourcesPath {
		// apt reads its sources as root.
		s.warnUnsearchable(hostPath)
	}
	st.Files = append(st.Files, e)
	drop := func() { st.Files = st.Files[:len(st.Files)-1] }
	if err := s.writeState(st, false); err != nil {
		drop()
		return err
	}
	if e.Backup != "" {
		if err := os.Rename(dst, s.abs(e.Backup)); err != nil {
			drop()
			return err
		}
		s.say("moved %s to %s", hostPath, e.Backup)
	}
	res, err := clientcfg.WriteManaged(dst, content)
	switch {
	case err != nil:
		return err
	case res == clientcfg.StateUserOwned:
		return errors.New("the file changed while it was written")
	}
	s.say("wrote %s", hostPath)
	return nil
}

// planBackup returns the backup directory path the operator's file at dst
// must move to before the agent's file replaces it, "" when nothing needs a
// backup (no file, or the agent's own). Anything but a regular file or a
// link there is an error.
func (s *setup) planBackup(hostPath, dst string) (string, error) {
	fi, err := os.Lstat(dst)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", nil
	case err != nil:
		return "", err
	case fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0:
		own, err := clientcfg.IsManagedFile(dst)
		if err != nil || own {
			return "", err
		}
		return s.backupName(hostPath)
	}
	return "", errors.New("not a regular file")
}

// trackCreated records the tracked directories among created that the state
// does not name yet.
func (st *state) trackCreated(created []string) {
	for _, d := range created {
		if slices.Contains(trackedDirs, d) && !slices.Contains(st.CreatedDirs, d) {
			st.CreatedDirs = append(st.CreatedDirs, d)
		}
	}
}

// backupName picks the backup of hostPath: its base name in the backup
// directory, or a numbered one while an earlier backup of it is kept. It
// creates the directory (root-only, 0700).
func (s *setup) backupName(hostPath string) (string, error) {
	if _, err := s.ensureDir(stateDir, stateDirMode, true); err != nil {
		return "", err
	}
	if _, err := s.ensureDir(backupDir, backupDirMode, true); err != nil {
		return "", err
	}
	base := path.Base(hostPath)
	for i := 0; i <= maxBackupSuffix; i++ {
		name := base
		if i > 0 {
			name += "." + strconv.Itoa(i)
		}
		if bk := backupDir + "/" + name; !s.exists(bk) {
			return bk, nil
		}
	}
	return "", errors.New("too many kept backups in " + backupDir)
}

// ensureDir creates the missing directories of hostDir below Root, each
// chmodded to mode afterwards, so root's umask (027, 077) cannot leave a
// directory others must read (the agent reads the state, every user's pip
// and uv read /etc/uv) unreadable, and returns the host paths it created.
// With own the last directory is mirror-setup's own and gets mode even when
// it exists already; a directory the operator made is otherwise left as it
// is. Inside mirror-setup's own tree (/etc/op-ai-mirror) a symlink is
// refused; elsewhere (/etc, /etc/uv) a symlink to a directory is the
// operator's layout and is followed.
func (s *setup) ensureDir(hostDir string, mode os.FileMode, own bool) ([]string, error) {
	var created []string
	cur, host := s.o.Root, ""
	parts := strings.Split(strings.Trim(hostDir, "/"), "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		cur, host = filepath.Join(cur, part), host+"/"+part
		made, err := ensureOne(cur, host, mode, own && i == len(parts)-1)
		if made {
			created = append(created, host)
		}
		if err != nil {
			return created, err
		}
	}
	return created, nil
}

// ensureOne makes sure the directory cur (host path host) exists, reporting
// whether it created it. A directory that exists already keeps its mode
// unless chmodExisting.
func ensureOne(cur, host string, mode os.FileMode, chmodExisting bool) (made bool, err error) {
	ownTree := host == stateDir || strings.HasPrefix(host, stateDir+"/")
	fi, err := os.Lstat(cur)
	if errors.Is(err, os.ErrNotExist) {
		err = mkdir(cur, mode)
		if err == nil {
			return true, os.Chmod(cur, mode)
		}
		if !errors.Is(err, os.ErrExist) {
			return false, err
		}
		// It appeared meanwhile: not ours, judged like any existing one.
		fi, err = os.Lstat(cur)
	}
	switch {
	case err != nil:
		return false, err
	case fi.Mode()&os.ModeSymlink != 0 && !ownTree:
		if target, err := os.Stat(cur); err != nil || !target.IsDir() {
			return false, errors.New("not a directory: " + host)
		}
		return false, nil
	case !fi.IsDir():
		return false, errors.New("not a directory: " + host)
	case !chmodExisting:
		return false, nil
	}
	return false, os.Chmod(cur, mode)
}

// mkdir is os.Mkdir; a test replaces it to make a directory appear between
// the Lstat and the Mkdir.
var mkdir = os.Mkdir

// warnUnsearchable warns when a directory above the system file at hostPath
// (below Root) is not searchable by other users: non-root pip and uv cannot
// read the file then. The operator's directory mode is not changed.
func (s *setup) warnUnsearchable(hostPath string) {
	cur, host := s.o.Root, ""
	for _, part := range strings.Split(strings.Trim(path.Dir(hostPath), "/"), "/") {
		cur, host = filepath.Join(cur, part), host+"/"+part
		if fi, err := os.Stat(cur); err == nil && fi.Mode().Perm()&0o001 == 0 {
			s.say("warning: %s is not searchable by other users; non-root pip and uv cannot read %s", host, hostPath)
			return
		}
	}
}

// testHookWriteState runs first in writeState (final: the run's last state
// write); an error fails that write. nil outside tests.
var testHookWriteState func(final bool) error

// writeState writes state.json atomically, mode 0644 in a 0755 directory
// (the agent reads it as its own user): version 3 when it records Apt, OCI,
// Docker or DockerFile, else version 2 when it records the /etc/environment
// block, else version 1.
// final marks the run's last write; the others are journal writes before a
// change.
func (s *setup) writeState(st *state, final bool) error {
	if testHookWriteState != nil {
		if err := testHookWriteState(final); err != nil {
			return err
		}
	}
	switch {
	case st.Apt != nil || len(st.OCI) > 0 || st.Docker != "" || st.DockerFile != nil:
		st.Version = stateVersionV3
	case st.Environment != nil:
		st.Version = stateVersionEnv
	default:
		st.Version = stateVersion
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if _, err := s.ensureDir(stateDir, stateDirMode, true); err != nil {
		return err
	}
	dir := s.abs(stateDir)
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
