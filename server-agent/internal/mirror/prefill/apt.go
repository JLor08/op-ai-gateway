// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"errors"
	"op-ai-server-agent/internal/mirror/apt"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// aptPath is apt-get's whole PATH: the system directories only.
const aptPath = "/usr/sbin:/usr/bin:/sbin:/bin"

// defaultArch is the apt type's default target architecture.
const defaultArch = "amd64"

// The rules for what goes into the private apt.conf and sources.list: the
// apt type's descriptor patterns, checked again here so no value of the run
// can add a line, an option or a quote to either file.
var (
	codenameRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	archRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	componentRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9/-]{0,63}$`)
	suiteSuffixRe = regexp.MustCompile(`^(-[a-z][a-z0-9-]{0,30})?$`)
	sourceNameRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

// aptIndexTargets enables the optional indexes a stock Ubuntu client fetches
// besides Packages and Translation: command-not-found's Commands files and
// AppStream's DEP-11 components and icons, defined as Ubuntu's
// command-not-found and appstream packages define them (50command-not-found,
// 50appstream), so an offline client's "apt-get update" finds them in the
// mirror. Other optional targets (Contents) are not prefilled.
const aptIndexTargets = `Acquire::IndexTargets {
  deb::CNF {
    MetaKey "$(COMPONENT)/cnf/Commands-$(NATIVE_ARCHITECTURE)";
    ShortDescription "Commands-$(NATIVE_ARCHITECTURE)";
    Description "$(RELEASE)/$(COMPONENT) $(NATIVE_ARCHITECTURE) c-n-f Metadata";
    flatMetaKey "cnf/Commands-$(NATIVE_ARCHITECTURE)";
    flatDescription "$(RELEASE) c-n-f Metadata";
  };
  deb::DEP-11 {
    MetaKey "$(COMPONENT)/dep11/Components-$(NATIVE_ARCHITECTURE).yml";
    ShortDescription "Components-$(NATIVE_ARCHITECTURE)";
    Description "$(RELEASE)/$(COMPONENT) $(NATIVE_ARCHITECTURE) DEP-11 Metadata";
    KeepCompressed "true";
    KeepCompressedAs "gz";
    DefaultEnabled "true";
  };
  deb::DEP-11-icons-small {
    MetaKey "$(COMPONENT)/dep11/icons-48x48.tar";
    ShortDescription "icons-48x48";
    Description "$(RELEASE)/$(COMPONENT) DEP-11 48x48 Icons";
    KeepCompressed "true";
    KeepCompressedAs "gz";
    DefaultEnabled "true";
  };
  deb::DEP-11-icons {
    MetaKey "$(COMPONENT)/dep11/icons-64x64.tar";
    ShortDescription "icons-64x64";
    Description "$(RELEASE)/$(COMPONENT) DEP-11 64x64 Icons";
    KeepCompressed "true";
    KeepCompressedAs "gz";
    DefaultEnabled "true";
  };
};
`

// aptTreeDirs are the directories of a run's apt-get tree.
var aptTreeDirs = []string{
	"state/lists/partial", "etc/sources.list.d", "etc/apt.conf.d", "etc/preferences.d",
	"cache", "archives/partial", "log",
}

// aptRun is what the apt entries of a run share: the private tree the first
// one prepares and the outcome of the run's one "apt-get update".
type aptRun struct {
	started bool
	tree    string          // "" until created
	env     []string        // apt-get's whole environment
	sources map[string]bool // the run's apt source names
	// code is what every apt entry of the run fails with ("" = the tree is
	// ready and the update succeeded).
	code string
	// over: the run's artifacts outgrew the report bound, so the run ends
	// with this entry and apt-get runs no more.
	over bool
}

// remove deletes the run's tree.
func (a *aptRun) remove() {
	if a.tree != "" {
		_ = os.RemoveAll(a.tree)
	}
}

// aptEntry fetches one apt entry's package with its dependencies and
// returns its error code ("" = ok).
func (r *Runner) aptEntry(ctx context.Context, env *entryEnv, e transfer.MirrorPrefillEntry) string {
	if code := r.aptRefusal(env.run, e); code != "" {
		return code
	}
	a := env.apt
	if !a.started {
		a.started = true
		a.code = r.aptPrepare(ctx, env, e.Index)
	}
	if a.code != "" || a.over {
		return a.code
	}
	return r.aptGet(ctx, env, e.Index, "-q", "install", "--download-only", "-y", e.Spec)
}

// aptRefusal is the code of an apt entry that cannot run at all ("" = it
// can).
func (r *Runner) aptRefusal(run transfer.MirrorPrefillRun, e transfer.MirrorPrefillEntry) string {
	switch {
	case !apt.ValidPackageSpec(e.Spec):
		r.log.Warn("mirror: prefill apt spec refused", "run", run.RunID, "entry", e.Index)
		return codeSpecInvalid
	case r.opts.AptGet == "":
		r.log.Warn("mirror: prefill needs apt-get, which is not configured", "run", run.RunID, "entry", e.Index)
		return codeToolMissing
	case !r.opts.DebianFamily():
		r.log.Warn("mirror: apt prefill needs a Debian-family host", "run", run.RunID, "entry", e.Index)
		return codeHostUnsupported
	case !slices.ContainsFunc(run.Sources, func(s transfer.MirrorRouteSource) bool { return s.Type == typeAPT }):
		return codeNoSource
	}
	return ""
}

// aptPrepare writes the run's tree and runs "apt-get update" in it,
// returning the code every apt entry of the run then fails with.
func (r *Runner) aptPrepare(ctx context.Context, env *entryEnv, index int) string {
	runID := env.run.RunID
	if env.base == nil {
		r.log.Warn("mirror: apt prefill cannot run: the internal endpoint URL is not usable", "run", runID)
		return codeResolveFailed
	}
	arch, list, names, reason := aptSourcesList(env.run, env.base.String())
	if reason != "" {
		r.log.Warn("mirror: apt prefill cannot run", "run", runID, "reason", reason)
		return codeResolveFailed
	}
	tree, err := os.MkdirTemp(r.opts.TempDir, "op-mirror-apt-")
	if err != nil {
		r.log.Warn("mirror: apt prefill could not create its directory", "run", runID, "error", err)
		return codeResolveFailed
	}
	env.apt.tree = tree
	if err := writeAptTree(tree, aptConf(tree, arch, r.opts.Euid() == 0), list); err != nil {
		r.log.Warn("mirror: apt prefill could not write its configuration", "run", runID, "error", redact(err.Error()))
		return codeResolveFailed
	}
	env.apt.sources = names
	env.apt.env = []string{"APT_CONFIG=" + tree + "/apt.conf", "PATH=" + aptPath, "LC_ALL=C", "HOME=" + tree}
	return r.aptGet(ctx, env, index, "-q", "update")
}

// aptSourcesList checks the run's apt target and sources and returns the
// architecture, the sources.list text (for every apt source in run order,
// one line per suite) and the apt source names; reason says why the run's
// values cannot be used ("" = they can).
//
// Every source is trusted=yes: the mirror never checks apt signatures, the
// clients do, each against its own Signed-By keyring, with the release
// files the mirror passes on unchanged (ADR-142). apt-get here only has to
// fetch the packages.
func aptSourcesList(run transfer.MirrorPrefillRun, base string) (arch, list string, names map[string]bool, reason string) {
	codename := run.Target[apt.TargetCodename]
	if !codenameRe.MatchString(codename) {
		return "", "", nil, "the target codename is not valid"
	}
	arch = run.Target[apt.TargetArch]
	if arch == "" {
		arch = defaultArch
	}
	if !archRe.MatchString(arch) {
		return "", "", nil, "the target architecture is not valid"
	}
	var b strings.Builder
	names = map[string]bool{}
	for _, s := range run.Sources {
		if s.Type != typeAPT || names[s.Name] {
			continue
		}
		lines, why := aptSourceLines(s, codename, arch, base)
		if why != "" {
			return "", "", nil, why
		}
		names[s.Name] = true
		b.WriteString(lines)
	}
	return arch, b.String(), names, ""
}

// aptSourceLines are the sources.list lines of one apt source.
func aptSourceLines(s transfer.MirrorRouteSource, codename, arch, base string) (string, string) {
	if !sourceNameRe.MatchString(s.Name) {
		return "", "an apt source name is not valid"
	}
	comps := strings.Split(s.Config[apt.ComponentsField], ",")
	for _, c := range comps {
		if !componentRe.MatchString(c) {
			return "", "the components of apt source " + s.Name + " are not valid"
		}
	}
	suffixes := s.Config[apt.SuiteSuffixesField]
	for _, suf := range strings.Split(suffixes, ",") {
		if !suiteSuffixRe.MatchString(suf) {
			return "", "the suite suffixes of apt source " + s.Name + " are not valid"
		}
	}
	var b strings.Builder
	for _, suite := range apt.Suites(codename, suffixes) {
		b.WriteString("deb [trusted=yes arch=" + arch + "] " + base + s.Name + "/ " + suite + " " + strings.Join(comps, " ") + "\n")
	}
	return b.String(), ""
}

// aptConf is the run's apt.conf: every directory below tree (so neither
// the host's apt configuration, sources and state nor its lock are used),
// the target architecture only, English translations, no proxy, no
// retries, and an update that fails when any index fails. As root (root true) apt-get keeps running as root rather than
// dropping to its sandbox user, which could not write the 0700 tree.
func aptConf(tree, arch string, root bool) string {
	var b strings.Builder
	for _, d := range [][2]string{
		{"Dir", "/"},
		{"Dir::State", "/state/"},
		{"Dir::State::status", "/state/status"},
		{"Dir::Etc", "/etc/"},
		{"Dir::Etc::SourceList", "/etc/sources.list"},
		{"Dir::Etc::SourceParts", "/etc/sources.list.d/"},
		{"Dir::Etc::Parts", "/etc/apt.conf.d/"},
		{"Dir::Etc::Preferences", "/etc/preferences"},
		{"Dir::Etc::PreferencesParts", "/etc/preferences.d/"},
		{"Dir::Cache", "/cache/"},
		{"Dir::Cache::archives", "/archives/"},
		{"Dir::Log", "/log/"},
	} {
		b.WriteString(d[0] + ` "` + tree + d[1] + "\";\n")
	}
	b.WriteString(`APT::Architecture "` + arch + "\";\n")
	b.WriteString(`APT::Architectures { "` + arch + "\"; };\n")
	b.WriteString("Debug::NoLocking \"true\";\nAcquire::Languages { \"en\"; };\nAcquire::http::Proxy \"DIRECT\";\nAcquire::Retries \"0\";\n")
	// Without it "apt-get update" exits 0 when an index fails to download,
	// and the run would go on with old or no lists.
	b.WriteString("APT::Update::Error-Mode \"any\";\n")
	if root {
		b.WriteString("APT::Sandbox::User \"root\";\n")
	}
	b.WriteString(aptIndexTargets)
	return b.String()
}

// writeAptTree writes the tree's directories (0700), apt.conf, sources.list
// and an empty dpkg status (0600). A tree path apt.conf cannot quote is
// refused.
func writeAptTree(tree, conf, list string) error {
	if strings.ContainsAny(tree, "\"\\\r\n") {
		return errors.New("prefill: the temporary directory's path cannot be written to apt.conf")
	}
	for _, d := range aptTreeDirs {
		if err := os.MkdirAll(filepath.Join(tree, d), 0o700); err != nil {
			return err
		}
	}
	for name, content := range map[string]string{"apt.conf": conf, "etc/sources.list": list, "state/status": ""} {
		if err := os.WriteFile(filepath.Join(tree, name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// aptGet runs apt-get with args in the run's tree, bounded by
// Options.Timeout; then reports the endpoint's new records of the run's apt
// sources and publishes progress. It returns the call's error code ("" =
// ok, or the run is over its report bound and ends: over is set).
func (r *Runner) aptGet(ctx context.Context, env *entryEnv, index int, args ...string) string {
	mark := len(env.records())
	callCtx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	defer cancel()
	_, stderr, err := r.opts.Run(callCtx, r.opts.AptGet, args, env.apt.env, nil)
	if recs := env.records(); len(recs) > mark {
		for _, rec := range recs[mark:] {
			if env.apt.sources[rec.Source] {
				env.arts.add(rec.Source, rec.Holder, rec.Key)
			}
		}
	}
	if !env.fileDone() {
		env.apt.over = true
		return ""
	}
	if err == nil {
		return ""
	}
	runID, call := env.run.RunID, args[1]
	switch {
	case ctx.Err() != nil:
		r.log.Debug("mirror: prefill apt-get stopped, the run was cancelled", "run", runID, "entry", index)
		return codeResolveFailed
	case toolNotFound(err):
		r.log.Warn("mirror: prefill tool apt-get not found", "run", runID, "entry", index)
		return codeToolMissing
	case errors.Is(callCtx.Err(), context.DeadlineExceeded):
		r.log.Warn("mirror: prefill apt-get timed out", "run", runID, "entry", index, "call", call, "timeout", r.opts.Timeout)
	default:
		r.log.Warn("mirror: prefill apt-get failed", "run", runID, "entry", index, "call", call, "error", redact(err.Error()))
	}
	r.log.Debug("mirror: prefill apt-get stderr", "run", runID, "entry", index, "call", call, "stderr", boundedOutput(stderr))
	return codeResolveFailed
}
