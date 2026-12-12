// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/transfer"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// aptToken is a run token of the internal endpoint's form (64 hex).
const aptToken = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

const aptBase = "http://127.0.0.1:41234/r/" + aptToken + "/"

// aptCall is one recorded apt-get run with the tree as it was during it.
type aptCall struct {
	name      string
	args, env []string
	tree      string
	treeMode  os.FileMode
	conf      string
	sources   string
	status    []byte
	statusErr error
}

// fakeApt plays apt-get: per call key ("update" or the install's spec) it
// appends records to the endpoint's record and fails with err[key].
type fakeApt struct {
	mu      sync.Mutex
	calls   []aptCall
	records map[string][]mirror.FetchRecord
	err     map[string]error
	stderr  string
	fetched []mirror.FetchRecord
}

func callKey(args []string) string {
	if slices.Contains(args, "update") {
		return "update"
	}
	return args[len(args)-1]
}

func (f *fakeApt) run(_ context.Context, name string, args, env []string, _ []byte) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := aptCall{name: name, args: slices.Clone(args), env: slices.Clone(env)}
	for _, kv := range env {
		if home, ok := strings.CutPrefix(kv, "HOME="); ok {
			c.tree = home
		}
	}
	if fi, err := os.Stat(c.tree); err == nil {
		c.treeMode = fi.Mode()
	}
	conf, _ := os.ReadFile(filepath.Join(c.tree, "apt.conf"))
	sources, _ := os.ReadFile(filepath.Join(c.tree, "etc", "sources.list"))
	c.conf, c.sources = string(conf), string(sources)
	c.status, c.statusErr = os.ReadFile(filepath.Join(c.tree, "state", "status"))
	f.calls = append(f.calls, c)
	k := callKey(args)
	f.fetched = append(f.fetched, f.records[k]...)
	return nil, []byte(f.stderr), f.err[k]
}

func (f *fakeApt) fetchedRecords() []mirror.FetchRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.fetched)
}

func (f *fakeApt) recorded() []aptCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// newAptRunner is a Runner with f as apt-get on a Debian-family host. Every
// apt test goes through it, so it skips them all on Windows: apt prefill
// runs on Debian-family hosts only, and the tree's Windows paths hold "\",
// which apt.conf cannot quote (writeAptTree refuses them by design).
func newAptRunner(t *testing.T, f *fakeApt, mod func(*Options)) *Runner {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("apt prefill runs on Debian-family hosts only; a Windows tree path cannot be written to apt.conf")
	}
	o := Options{
		AptGet:       "/usr/bin/apt-get",
		Run:          f.run,
		DebianFamily: func() bool { return true },
		Euid:         func() int { return 1000 },
		TempDir:      t.TempDir(),
	}
	if mod != nil {
		mod(&o)
	}
	return New(o)
}

func aptSources() []transfer.MirrorRouteSource {
	return []transfer.MirrorRouteSource{
		{Name: "ubuntu", Type: "apt", Primary: true, Config: map[string]string{"base_url": "https://archive.example.org/ubuntu/", "suite_suffixes": ",-updates", "components": "main,universe"}},
		{Name: "pypi", Type: "pypi"},
		{Name: "ubuntu-security", Type: "apt", Config: map[string]string{"base_url": "https://security.example.org/ubuntu/", "suite_suffixes": "-security", "components": "main"}},
	}
}

func aptPrefillRun(entries ...transfer.MirrorPrefillEntry) transfer.MirrorPrefillRun {
	return transfer.MirrorPrefillRun{
		RunID:   "run-apt",
		Target:  map[string]string{"codename": "noble", "arch": "amd64"},
		Sources: aptSources(),
		Entries: entries,
	}
}

func aptEntry(i int, spec string) transfer.MirrorPrefillEntry {
	return transfer.MirrorPrefillEntry{Index: i, Type: "apt", Spec: spec}
}

// runApt runs r against aptBase with f's record and returns the terminal
// result and every progress report.
func runApt(r *Runner, pr transfer.MirrorPrefillRun, f *fakeApt) (transfer.MirrorPrefillResult, []transfer.MirrorPrefillResult) {
	var progress []transfer.MirrorPrefillResult
	res := r.Run(context.Background(), pr, aptBase, f.fetchedRecords, func(p transfer.MirrorPrefillResult) { progress = append(progress, p) })
	return res, progress
}

func TestAptEntryWritesPrivateTree(t *testing.T) {
	f := &fakeApt{}
	res, _ := runApt(newAptRunner(t, f, nil), aptPrefillRun(aptEntry(0, "curl")), f)
	if res.State != "done" || entryOf(t, res, 0).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	calls := f.recorded()
	if len(calls) != 2 {
		t.Fatalf("calls %+v", calls)
	}
	c := calls[0]
	if c.name != "/usr/bin/apt-get" {
		t.Errorf("program %q", c.name)
	}
	wantSources := "deb [trusted=yes arch=amd64] " + aptBase + "ubuntu/ noble main universe\n" +
		"deb [trusted=yes arch=amd64] " + aptBase + "ubuntu/ noble-updates main universe\n" +
		"deb [trusted=yes arch=amd64] " + aptBase + "ubuntu-security/ noble-security main\n"
	if c.sources != wantSources {
		t.Errorf("sources.list:\n%s\nwant:\n%s", c.sources, wantSources)
	}
	for _, line := range []string{
		`Dir "` + c.tree + `/";`,
		`Dir::State "` + c.tree + `/state/";`,
		`Dir::State::status "` + c.tree + `/state/status";`,
		`Dir::Etc "` + c.tree + `/etc/";`,
		`Dir::Etc::SourceList "` + c.tree + `/etc/sources.list";`,
		`Dir::Etc::SourceParts "` + c.tree + `/etc/sources.list.d/";`,
		`Dir::Etc::Parts "` + c.tree + `/etc/apt.conf.d/";`,
		`Dir::Etc::Preferences "` + c.tree + `/etc/preferences";`,
		`Dir::Etc::PreferencesParts "` + c.tree + `/etc/preferences.d/";`,
		`Dir::Cache "` + c.tree + `/cache/";`,
		`Dir::Cache::archives "` + c.tree + `/archives/";`,
		`Dir::Log "` + c.tree + `/log/";`,
		`APT::Architecture "amd64";`,
		`APT::Architectures { "amd64"; };`,
		`Debug::NoLocking "true";`,
		`Acquire::Languages { "en"; };`,
		`Acquire::http::Proxy "DIRECT";`,
		`Acquire::Retries "0";`,
		`APT::Update::Error-Mode "any";`,
		`APT::Cmd::Pattern-Only "true";`,
	} {
		if !slices.Contains(strings.Split(c.conf, "\n"), line) {
			t.Errorf("apt.conf lacks %q:\n%s", line, c.conf)
		}
	}
	if !filepath.IsAbs(c.tree) || c.treeMode.Perm() != 0o700 || !c.treeMode.IsDir() {
		t.Errorf("tree %q mode %v", c.tree, c.treeMode)
	}
	if c.statusErr != nil || len(c.status) != 0 {
		t.Errorf("state/status %q, %v; want an empty file", c.status, c.statusErr)
	}
	wantEnv := []string{"APT_CONFIG=" + c.tree + "/apt.conf", "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "HOME=" + c.tree}
	for _, call := range calls {
		if !slices.Equal(call.env, wantEnv) {
			t.Errorf("env %q, want %q", call.env, wantEnv)
		}
		for _, a := range call.args {
			if strings.Contains(a, "/r/") || strings.Contains(a, aptToken) {
				t.Errorf("argument %q carries the endpoint URL", a)
			}
		}
	}
}

// TestAptConfEnablesUbuntuIndexTargets: the optional index targets stock
// Ubuntu clients fetch (command-not-found and AppStream) are fetched too, as
// Ubuntu's apt configuration defines them.
func TestAptConfEnablesUbuntuIndexTargets(t *testing.T) {
	f := &fakeApt{}
	runApt(newAptRunner(t, f, nil), aptPrefillRun(aptEntry(0, "curl")), f)
	conf := f.recorded()[0].conf
	for _, want := range []string{
		`MetaKey "$(COMPONENT)/cnf/Commands-$(NATIVE_ARCHITECTURE)";`,
		`MetaKey "$(COMPONENT)/dep11/Components-$(NATIVE_ARCHITECTURE).yml";`,
		`MetaKey "$(COMPONENT)/dep11/icons-48x48.tar";`,
		`MetaKey "$(COMPONENT)/dep11/icons-64x64.tar";`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("apt.conf lacks %q:\n%s", want, conf)
		}
	}
	if strings.Count(conf, `DefaultEnabled "true";`) != 3 || strings.Contains(conf, "Contents-") {
		t.Errorf("index targets:\n%s", conf)
	}
}

func TestAptUpdateOncePerRun(t *testing.T) {
	f := &fakeApt{}
	res, _ := runApt(newAptRunner(t, f, nil), aptPrefillRun(aptEntry(0, "libc6"), aptEntry(1, "curl")), f)
	if res.State != "done" || entryOf(t, res, 0).State != "ok" || entryOf(t, res, 1).State != "ok" {
		t.Fatalf("run %+v", res)
	}
	var got [][]string
	for _, c := range f.recorded() {
		got = append(got, c.args)
	}
	want := [][]string{
		{"-q", "update"},
		{"-q", "install", "--download-only", "-y", "libc6"},
		{"-q", "install", "--download-only", "-y", "curl"},
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("calls %q, want %q", got, want)
	}
}

func TestAptEntryReportsRecords(t *testing.T) {
	inRel := mirror.FetchRecord{Source: "ubuntu", Key: "dists/noble/InRelease"}
	secRel := mirror.FetchRecord{Source: "ubuntu-security", Holder: "s2", Key: "dists/noble-security/InRelease"}
	libc6 := mirror.FetchRecord{Source: "ubuntu", Key: "pool/main/g/glibc/libc6_2.39_amd64.deb"}
	curl := mirror.FetchRecord{Source: "ubuntu-security", Holder: "s2", Key: "pool/main/c/curl/curl_8.5.0_amd64.deb"}
	f := &fakeApt{records: map[string][]mirror.FetchRecord{
		"update": {inRel, secRel, {Source: "pypi", Key: "simple/demo/"}},
		"libc6":  {libc6},
		"curl":   {curl},
	}}
	// Records made before the run's apt-get calls are not the entry's.
	f.fetched = []mirror.FetchRecord{{Source: "ubuntu", Key: "pool/earlier.deb"}}
	res, progress := runApt(newAptRunner(t, f, nil), aptPrefillRun(aptEntry(0, "libc6"), aptEntry(1, "curl")), f)
	assertArtifacts(t, res.Artifacts, []transfer.MirrorArtifacts{
		{Source: "ubuntu", Paths: []string{inRel.Key, libc6.Key}},
		{Source: "ubuntu-security", HolderServerID: "s2", Paths: []string{secRel.Key, curl.Key}},
	})
	// Progress after update, after install libc6, entry 0, after install
	// curl, entry 1.
	if len(progress) != 5 {
		t.Fatalf("%d progress reports, want 5", len(progress))
	}
	if len(progress[0].Entries) != 0 {
		t.Errorf("after update: entries %+v", progress[0].Entries)
	}
	assertArtifacts(t, progress[0].Artifacts, []transfer.MirrorArtifacts{
		{Source: "ubuntu", Paths: []string{inRel.Key}},
		{Source: "ubuntu-security", HolderServerID: "s2", Paths: []string{secRel.Key}},
	})
	assertArtifacts(t, progress[1].Artifacts, []transfer.MirrorArtifacts{
		{Source: "ubuntu", Paths: []string{inRel.Key, libc6.Key}},
		{Source: "ubuntu-security", HolderServerID: "s2", Paths: []string{secRel.Key}},
	})
	if len(progress[3].Entries) != 1 || len(progress[3].Artifacts) != 2 || len(progress[3].Artifacts[1].Paths) != 2 {
		t.Errorf("after install curl: %+v", progress[3])
	}
}

func TestAptEntryCodes(t *testing.T) {
	failed := func(code string) transfer.MirrorPrefillEntryResult {
		return transfer.MirrorPrefillEntryResult{State: "failed", Code: code, Message: messages[code]}
	}
	check := func(name string, got transfer.MirrorPrefillEntryResult, want transfer.MirrorPrefillEntryResult) {
		t.Helper()
		got.Index = 0
		if got != want {
			t.Errorf("%s: entry %+v, want %+v", name, got, want)
		}
	}
	for _, spec := range []string{"-o", "-oAPT::Update::Pre-Invoke=x", "curl -o x", "Curl", "curl\nx", "curl=", strings.Repeat("a", 201)} {
		f := &fakeApt{}
		res, _ := runApt(newAptRunner(t, f, nil), aptPrefillRun(aptEntry(0, spec)), f)
		check(fmt.Sprintf("spec %q", spec), entryOf(t, res, 0), failed("mirror.prefill_spec_invalid"))
		if len(f.recorded()) != 0 {
			t.Errorf("spec %q: apt-get ran", spec)
		}
	}

	f := &fakeApt{}
	res, _ := runApt(newAptRunner(t, f, func(o *Options) { o.AptGet = "" }), aptPrefillRun(aptEntry(0, "curl")), f)
	check("no apt-get", entryOf(t, res, 0), failed("mirror.prefill_tool_missing"))

	res, _ = runApt(newAptRunner(t, f, func(o *Options) { o.DebianFamily = func() bool { return false } }), aptPrefillRun(aptEntry(0, "curl")), f)
	check("not Debian", entryOf(t, res, 0), failed("mirror.prefill_host_unsupported"))
	if messages["mirror.prefill_host_unsupported"] != "the storage server is not a Debian-family host" {
		t.Errorf("message %q", messages["mirror.prefill_host_unsupported"])
	}

	pr := aptPrefillRun(aptEntry(0, "curl"))
	pr.Sources = []transfer.MirrorRouteSource{{Name: "pypi", Type: "pypi"}}
	res, _ = runApt(newAptRunner(t, f, nil), pr, f)
	check("no apt source", entryOf(t, res, 0), failed("mirror.prefill_no_source"))
	if len(f.recorded()) != 0 {
		t.Errorf("apt-get ran: %+v", f.recorded())
	}

	// A failed update fails every apt entry; a pypi entry between them is
	// not affected.
	exit100 := exitError(t, 100)
	f = &fakeApt{err: map[string]error{"update": exit100}}
	uv := &fakeUV{out: map[string]string{}}
	r := newAptRunner(t, f, func(o *Options) { o.UV = "/opt/uv/bin/uv"; o.Run = dispatchRun(f, uv) })
	pr = aptPrefillRun(aptEntry(0, "libc6"), transfer.MirrorPrefillEntry{Index: 1, Type: "pypi", Spec: ""}, aptEntry(2, "curl"))
	pr.Target["platform"], pr.Target["python_version"] = "linux-x86_64", "3.12"
	res, _ = runApt(r, pr, f)
	check("update failed, entry 0", entryOf(t, res, 0), failed("mirror.prefill_resolve_failed"))
	check("update failed, entry 2", entryOf(t, res, 2), failed("mirror.prefill_resolve_failed"))
	if len(f.recorded()) != 1 || entryOf(t, res, 1).State != "ok" || res.State != "done" {
		t.Errorf("calls %d, result %+v", len(f.recorded()), res)
	}

	// A failed install fails its entry; the next still runs.
	f = &fakeApt{err: map[string]error{"libc6": exit100}}
	res, _ = runApt(newAptRunner(t, f, nil), aptPrefillRun(aptEntry(0, "libc6"), aptEntry(1, "curl")), f)
	check("install failed", entryOf(t, res, 0), failed("mirror.prefill_resolve_failed"))
	if entryOf(t, res, 1).State != "ok" || len(f.recorded()) != 3 {
		t.Errorf("result %+v, calls %d", res, len(f.recorded()))
	}

	// An apt-get that is not there is a missing tool.
	f = &fakeApt{err: map[string]error{"update": &os.PathError{Op: "fork/exec", Path: "/usr/bin/apt-get", Err: os.ErrNotExist}}}
	res, _ = runApt(newAptRunner(t, f, nil), aptPrefillRun(aptEntry(0, "curl")), f)
	check("apt-get absent", entryOf(t, res, 0), failed("mirror.prefill_tool_missing"))
}

// dispatchRun sends apt-get runs to f and everything else to uv.
func dispatchRun(f *fakeApt, uv *fakeUV) func(context.Context, string, []string, []string, []byte) ([]byte, []byte, error) {
	return func(ctx context.Context, name string, args, env []string, stdin []byte) ([]byte, []byte, error) {
		if strings.HasSuffix(name, "apt-get") {
			return f.run(ctx, name, args, env, stdin)
		}
		return uv.run(ctx, name, args, env, stdin)
	}
}

// exitError returns the *exec.ExitError of a process that exited with code.
func exitError(t *testing.T, code int) error {
	t.Helper()
	if runtime.GOOS == "windows" {
		return errors.New("exit status " + fmt.Sprint(code))
	}
	err := exec.Command("/bin/sh", "-c", "exit "+fmt.Sprint(code)).Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != code {
		t.Fatalf("exit error %v", err)
	}
	return err
}

func TestAptRefusesUnsafeRunConfig(t *testing.T) {
	for name, mod := range map[string]func(*transfer.MirrorPrefillRun){
		"codename with a quote":   func(pr *transfer.MirrorPrefillRun) { pr.Target["codename"] = `noble"` },
		"codename with a newline": func(pr *transfer.MirrorPrefillRun) { pr.Target["codename"] = "noble\ndeb http://evil.example/ x main" },
		"no codename":             func(pr *transfer.MirrorPrefillRun) { delete(pr.Target, "codename") },
		"arch breaking apt.conf": func(pr *transfer.MirrorPrefillRun) {
			pr.Target["arch"] = `amd64"; APT::Update::Pre-Invoke { "touch /tmp/x"; }; X "`
		},
		"components with a space":  func(pr *transfer.MirrorPrefillRun) { pr.Sources[0].Config["components"] = "main universe" },
		"no components":            func(pr *transfer.MirrorPrefillRun) { delete(pr.Sources[0].Config, "components") },
		"suffix not a suite part":  func(pr *transfer.MirrorPrefillRun) { pr.Sources[0].Config["suite_suffixes"] = ",updates" },
		"source name not wireable": func(pr *transfer.MirrorPrefillRun) { pr.Sources[0].Name = "Ubuntu/../x" },
	} {
		f := &fakeApt{}
		pr := aptPrefillRun(aptEntry(0, "curl"))
		pr.Sources = aptSources()
		mod(&pr)
		res, _ := runApt(newAptRunner(t, f, nil), pr, f)
		if got := entryOf(t, res, 0); got.Code != "mirror.prefill_resolve_failed" || len(f.recorded()) != 0 {
			t.Errorf("%s: entry %+v, calls %d", name, got, len(f.recorded()))
		}
	}
	// An absent arch is the type's default.
	f := &fakeApt{}
	pr := aptPrefillRun(aptEntry(0, "curl"))
	delete(pr.Target, "arch")
	runApt(newAptRunner(t, f, nil), pr, f)
	if calls := f.recorded(); len(calls) != 2 || !strings.Contains(calls[0].conf, `APT::Architecture "amd64";`) {
		t.Errorf("default arch: %+v", calls)
	}
}

func TestAptRootSandboxUser(t *testing.T) {
	for euid, want := range map[int]bool{0: true, 1000: false} {
		f := &fakeApt{}
		runApt(newAptRunner(t, f, func(o *Options) { o.Euid = func() int { return euid } }), aptPrefillRun(aptEntry(0, "curl")), f)
		calls := f.recorded()
		if len(calls) == 0 {
			t.Fatalf("euid %d: no call", euid)
		}
		if got := slices.Contains(strings.Split(calls[0].conf, "\n"), `APT::Sandbox::User "root";`); got != want {
			t.Errorf("euid %d: sandbox user line %v, want %v", euid, got, want)
		}
	}
}

func TestAptTreeRemoved(t *testing.T) {
	for name, f := range map[string]*fakeApt{
		"done":          {},
		"update failed": {err: map[string]error{"update": exitError(t, 100)}},
	} {
		tmp := t.TempDir()
		runApt(newAptRunner(t, f, func(o *Options) { o.TempDir = tmp }), aptPrefillRun(aptEntry(0, "curl")), f)
		tree := f.recorded()[0].tree
		if filepath.Dir(tree) != tmp {
			t.Errorf("%s: tree %q not below %q", name, tree, tmp)
		}
		if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: tree still there: %v", name, err)
		}
		if left, _ := os.ReadDir(tmp); len(left) != 0 {
			t.Errorf("%s: left behind %v", name, left)
		}
	}
	// A cancelled run removes it too.
	f := &fakeApt{}
	tmp := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	r := newAptRunner(t, f, func(o *Options) {
		o.TempDir = tmp
		o.Run = func(c context.Context, name string, args, env []string, stdin []byte) ([]byte, []byte, error) {
			cancel()
			return f.run(c, name, args, env, stdin)
		}
	})
	res := r.Run(ctx, aptPrefillRun(aptEntry(0, "curl")), aptBase, f.fetchedRecords, func(transfer.MirrorPrefillResult) {})
	if left, _ := os.ReadDir(tmp); res.State != "failed" || len(left) != 0 {
		t.Errorf("cancelled: %+v, left %v", res, left)
	}
}

// TestAptLogRedactsListFiles: apt-get names its list files after the
// source URL with "/" as "_", so the run token shows as _r_<token>_; a
// failure's output is logged with it redacted, like the endpoint URL.
func TestAptLogRedactsListFiles(t *testing.T) {
	f := &fakeApt{
		err: map[string]error{"update": exitError(t, 100)},
		stderr: "E: Failed to fetch " + aptBase + "ubuntu/dists/noble/InRelease\n" +
			"E: Could not open file " + "/tmp/op-mirror-apt-1/state/lists/127.0.0.1:41234_r_" + aptToken + "_ubuntu_dists_noble_InRelease\n",
	}
	r := newAptRunner(t, f, nil)
	logs := logBuffer(r)
	runApt(r, aptPrefillRun(aptEntry(0, "curl")), f)
	out := logs.String()
	if strings.Contains(out, aptToken) || !strings.Contains(out, "_r_<redacted>_") || !strings.Contains(out, "/r/<redacted>/") {
		t.Fatalf("log:\n%s", out)
	}
	// A token cut by the output bound is not left half-visible.
	long := strings.Repeat("x", stderrLogBytes-20) + "_r_" + aptToken + "_ubuntu_dists_noble_InRelease"
	if got := boundedOutput([]byte(long)); strings.Contains(got, aptToken[:16]) {
		t.Fatalf("bounded output %q", got)
	}
}

// TestAptRecordsReportBound: the report's artifact bound
// (transfer.MaxPrefillArtifactBytes, 512 KiB) holds for apt records: a run
// whose records outgrow it fails with mirror.prefill_too_large and no paths,
// and no progress carries more.
func TestAptRecordsReportBound(t *testing.T) {
	if transfer.MaxPrefillArtifactBytes != 512<<10 {
		t.Fatalf("bound %d", transfer.MaxPrefillArtifactBytes)
	}
	var many []mirror.FetchRecord
	for i := range 3000 {
		many = append(many, mirror.FetchRecord{Source: "ubuntu", Key: fmt.Sprintf("pool/main/%04d/%s.deb", i, strings.Repeat("p", 200))})
	}
	// Over the bound after an install: the next entry does not run. After
	// the update: not even the first install.
	for key, wantCalls := range map[string]int{"libc6": 2, "update": 1} {
		f := &fakeApt{records: map[string][]mirror.FetchRecord{key: many}}
		res, progress := runApt(newAptRunner(t, f, nil), aptPrefillRun(aptEntry(0, "libc6"), aptEntry(1, "curl")), f)
		if res.State != "failed" || res.Code != transfer.CodePrefillTooLarge || len(res.Artifacts) != 0 {
			t.Fatalf("%s: result %s %q artifacts=%d", key, res.State, res.Code, len(res.Artifacts))
		}
		if n := len(f.recorded()); n != wantCalls {
			t.Fatalf("%s: apt-get calls %d, want %d (the run stops)", key, n, wantCalls)
		}
		for _, p := range progress {
			if raw, _ := json.Marshal(p.Artifacts); len(raw) > transfer.MaxPrefillArtifactBytes {
				t.Fatalf("%s: progress with %d artifact bytes", key, len(raw))
			}
		}
	}
}

// TestAptExecRunner runs the default os/exec runner against
// testdata/fake-apt-get.sh, which checks its environment, argv and tree.
func TestAptExecRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake apt-get is a shell script")
	}
	script, err := filepath.Abs("testdata/fake-apt-get.sh")
	if err != nil {
		t.Fatal(err)
	}
	r := New(Options{AptGet: script, DebianFamily: func() bool { return true }, TempDir: t.TempDir()})
	logs := logBuffer(r)
	res := r.Run(context.Background(), aptPrefillRun(aptEntry(0, "curl"), aptEntry(1, "fail")), aptBase, nil, func(transfer.MirrorPrefillResult) {})
	if got := entryOf(t, res, 0); got.State != "ok" {
		t.Fatalf("entry 0 %+v, log:\n%s", got, logs)
	}
	if got := entryOf(t, res, 1); got.Code != "mirror.prefill_resolve_failed" {
		t.Fatalf("entry 1 %+v", got)
	}
	if out := logs.String(); strings.Contains(out, aptToken) || !strings.Contains(out, "_r_<redacted>_") {
		t.Fatalf("log:\n%s", out)
	}

	r = New(Options{AptGet: filepath.Join(t.TempDir(), "apt-get"), DebianFamily: func() bool { return true }, TempDir: t.TempDir()})
	res = r.Run(context.Background(), aptPrefillRun(aptEntry(0, "curl")), aptBase, nil, func(transfer.MirrorPrefillResult) {})
	if got := entryOf(t, res, 0); got.Code != "mirror.prefill_tool_missing" {
		t.Fatalf("absent apt-get: entry %+v", got)
	}
}
