// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package installhelper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"op-ai-server-agent/internal/diskspace"
	"op-ai-server-agent/internal/install"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/pkgfmt"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// maxScriptTimeout is the upper bound of install_script_timeout.
const maxScriptTimeout = 24 * time.Hour

// helperFeatures are what this helper can do beyond its protocol, as version
// lists them: mirror_env (run-script accepts the clientcfg.EnvNames entries)
// and mirror_config (the mirror-config command). The Windows agent uses a
// feature only with a helper that lists it.
var helperFeatures = []string{"mirror_env", "mirror_config"}

// cmdVersion answers {"protocol":1,"platform":"<pkgfmt.HostPlatform>",
// "features":[...]}.
func cmdVersion(*opts, io.Reader) (answer, error) {
	return answer{"protocol": Protocol, "platform": install.NativePlatform(), "features": helperFeatures}, nil
}

// cmdStatfs: --root. Answers {"total":<bytes>,"free":<bytes>} of the volume
// holding the root.
func cmdStatfs(o *opts, _ io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	_ = root.Close()
	total, free, err := diskspace.Usage(o.root)
	if err != nil {
		return nil, fail(install.CodeSpaceUnknown)
	}
	return answer{"total": total, "free": free}, nil
}

// cmdExtract: --root --job; header {"format","entries","limits"?}, payload
// the archive. Writes the archive to <root>/.staging/<job>/archive<ext>,
// then extracts it into <root>/.staging/<job>/tree (reset first) with
// install.ExtractInto (pkgfmt.Extract and its listing checks), and removes
// the archive file. Answers {}.
func cmdExtract(o *opts, stdin io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := checkJob(o.job); err != nil {
		return nil, err
	}
	var h extractHeader
	if err := readHeader(stdin, &h); err != nil {
		return nil, err
	}
	ext := pkgfmt.ArchiveExt(h.Format)
	if ext == "" {
		return nil, fail(pkgfmt.CodeFormat)
	}
	if len(h.Entries) == 0 {
		return nil, fail(CodeBadArgs)
	}
	lim := pkgfmt.DefaultLimits
	if h.Limits != nil {
		if h.Limits.MaxEntries <= 0 || h.Limits.MaxUnpackedBytes <= 0 {
			return nil, fail(CodeBadArgs)
		}
		lim = pkgfmt.Limits{MaxEntries: h.Limits.MaxEntries, MaxUnpackedBytes: h.Limits.MaxUnpackedBytes}
	}
	staging := stagingRel(o.job)
	if err := makeDirs(root, staging, 0o700); err != nil {
		return nil, err
	}
	archive := path.Join(staging, "archive"+ext)
	if err := writeNew(root, archive, stdin); err != nil {
		return nil, err
	}
	defer func() { _ = root.Remove(archive) }()
	abs := filepath.Join(o.root, filepath.FromSlash(archive))
	if err := install.ExtractInto(context.Background(), root, path.Join(staging, "tree"), abs, h.Format, h.Entries, lim); err != nil {
		return nil, err
	}
	return answer{}, nil
}

// writeNew writes r to a new 0600 file rel inside root (a file already
// there is removed first; it is never written through), synced.
func writeNew(root *os.Root, rel string, r io.Reader) error {
	if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(install.CodeIOFailed)
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fail(install.CodeIOFailed)
	}
	_, cerr := io.Copy(f, r)
	serr := f.Sync()
	if err := f.Close(); cerr != nil || serr != nil || err != nil {
		_ = root.Remove(rel)
		return fail(install.CodeIOFailed)
	}
	return nil
}

// cmdModelPut: --root --job --index --size --sha256; header {} (no
// fields), payload the file's bytes. Writes
// <root>/.staging/<job>/files/<index> (0600), hashing while writing; at most
// size+1 bytes are read. A size other than --size is copy.size_mismatch, a
// SHA-256 other than --sha256 copy.hash_mismatch; either removes the file.
// Answers {}.
func cmdModelPut(o *opts, stdin io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := checkJob(o.job); err != nil {
		return nil, err
	}
	if o.index < 0 || o.size < 0 || !pkgfmt.ValidSHA256(o.sha) {
		return nil, fail(CodeBadArgs)
	}
	var h struct{}
	if err := readHeader(stdin, &h); err != nil {
		return nil, err
	}
	files := path.Join(stagingRel(o.job), "files")
	if err := makeDirs(root, files, 0o700); err != nil {
		return nil, err
	}
	rel := path.Join(files, strconv.Itoa(o.index))
	hash := sha256.New()
	if err := writeNew(root, rel, io.TeeReader(io.LimitReader(stdin, o.size+1), hash)); err != nil {
		return nil, err
	}
	fi, err := root.Lstat(rel)
	switch {
	case err != nil || !fi.Mode().IsRegular():
		_ = root.Remove(rel)
		return nil, fail(install.CodeIOFailed)
	case fi.Size() != o.size:
		_ = root.Remove(rel)
		return nil, fail(install.CodeSizeMismatch)
	case hex.EncodeToString(hash.Sum(nil)) != o.sha:
		_ = root.Remove(rel)
		return nil, fail(install.CodeHashMismatch)
	}
	return answer{}, nil
}

// cmdAssemble: --root --job; header {"files":[{"index","rel_path"}]}.
// Builds a model's tree at <root>/.staging/<job>/tree (reset first) by
// moving each files/<index> to tree/<rel_path>, 0644
// (install.AssembleStaged). Answers {}.
func cmdAssemble(o *opts, stdin io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := checkJob(o.job); err != nil {
		return nil, err
	}
	var h assembleHeader
	if err := readHeader(stdin, &h); err != nil {
		return nil, err
	}
	if len(h.Files) == 0 {
		return nil, fail(CodeBadArgs)
	}
	staging := stagingRel(o.job)
	seenIdx, seenRel := map[int]struct{}{}, map[string]struct{}{}
	staged := make([]install.StagedFile, 0, len(h.Files))
	for _, f := range h.Files {
		_, dupI := seenIdx[f.Index]
		_, dupR := seenRel[f.RelPath]
		if f.Index < 0 || !pkgfmt.ValidRelPath(f.RelPath) || dupI || dupR {
			return nil, fail(CodeBadArgs)
		}
		seenIdx[f.Index], seenRel[f.RelPath] = struct{}{}, struct{}{}
		staged = append(staged, install.StagedFile{Staged: path.Join(staging, "files", strconv.Itoa(f.Index)), RelPath: f.RelPath})
	}
	if err := checkPackageDir(o.root, path.Join(staging, "files")); err != nil {
		return nil, err
	}
	for _, sf := range staged {
		if fi, err := root.Lstat(sf.Staged); err != nil || !fi.Mode().IsRegular() {
			return nil, fail(install.CodeIOFailed)
		}
	}
	tree := path.Join(staging, "tree")
	if err := root.RemoveAll(tree); err != nil {
		return nil, fail(install.CodeIOFailed)
	}
	if err := install.AssembleStaged(root, tree, staged); err != nil {
		return nil, err
	}
	return answer{}, nil
}

// cmdRename: --root --job --rel. Renames <root>/.staging/<job>/tree onto
// <root>/<rel>, which must not exist (install.target_exists); the parents are
// created 0755, every component a real directory. Answers {}.
func cmdRename(o *opts, _ io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := checkJob(o.job); err != nil {
		return nil, err
	}
	if _, err := checkRel(o.rel); err != nil {
		return nil, err
	}
	tree := path.Join(stagingRel(o.job), "tree")
	if err := checkPackageDir(o.root, tree); err != nil {
		return nil, err
	}
	parent := path.Dir(o.rel)
	if err := realDirsOrAbsent(root, parent); err != nil {
		return nil, err
	}
	if _, err := root.Lstat(o.rel); err == nil {
		return nil, fail(install.CodeTargetExists)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fail(install.CodeIOFailed)
	}
	if err := makeDirs(root, parent, 0o755); err != nil {
		return nil, err
	}
	if err := root.Rename(tree, o.rel); err != nil {
		if _, lerr := root.Lstat(o.rel); lerr == nil {
			return nil, fail(install.CodeTargetExists)
		}
		return nil, fail(install.CodeIOFailed)
	}
	return answer{}, nil
}

// cmdProbe: --root --rel --job. Reports, without changing anything, whether
// <root>/<rel> exists (final_exists: anything there, a link not followed)
// and whether <root>/.staging/<job>/tree is a real directory
// (staging_tree_exists). The Windows agent uses it to tell whether a rename
// it got no answer for happened. Path rules as rename: a linked or
// non-directory component on either path is helper.bad_path; a missing one
// means absent. Answers {"final_exists":bool,"staging_tree_exists":bool}.
func cmdProbe(o *opts, _ io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := checkJob(o.job); err != nil {
		return nil, err
	}
	if _, err := checkRel(o.rel); err != nil {
		return nil, err
	}
	final, err := probeLeaf(root, o.rel, false)
	if err != nil {
		return nil, err
	}
	tree, err := probeLeaf(root, path.Join(stagingRel(o.job), "tree"), true)
	if err != nil {
		return nil, err
	}
	return answer{"final_exists": final, "staging_tree_exists": tree}, nil
}

// probeLeaf reports whether rel exists inside root (dirOnly: as a real
// directory). Every component of its parent that exists must be a real
// directory (helper.bad_path); a missing one means rel is absent.
func probeLeaf(root *os.Root, rel string, dirOnly bool) (bool, error) {
	parent := path.Dir(rel)
	if err := realDirsOrAbsent(root, parent); err != nil {
		return false, err
	}
	fi, err := root.Lstat(rel)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, fail(install.CodeIOFailed)
	case dirOnly:
		return fi.IsDir(), nil
	}
	return true, nil
}

// cmdStagingList: --root. Lists the job directories below <root>/.staging
// (names that are valid job ids, sorted), so the Windows agent can remove
// those of jobs it no longer has. A missing .staging lists none; a linked
// or non-directory one is helper.bad_path. Answers {"jobs":[...]}.
func cmdStagingList(o *opts, _ io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	jobs := []string{}
	fi, err := root.Lstat(install.StagingDir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return answer{"jobs": jobs}, nil
	case err != nil:
		return nil, fail(install.CodeIOFailed)
	case !fi.IsDir():
		return nil, fail(CodeBadPath)
	}
	d, err := root.Open(install.StagingDir)
	if err != nil {
		return nil, fail(install.CodeIOFailed)
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return nil, fail(install.CodeIOFailed)
	}
	for _, n := range names {
		if pkgfmt.ValidSegment(n) {
			jobs = append(jobs, n)
		}
	}
	sort.Strings(jobs)
	return answer{"jobs": jobs}, nil
}

// requiredScriptEnv are the script env names a caller must set (the package
// facts). The clientcfg.EnvNames (the agent's mirror environment) it may set
// to any value; every other name of install.ScriptEnv it may only repeat
// with the value the helper computes (HOME the running user's, TMPDIR
// inherited or /tmp, PATH, LANG, OP_INSTALL_DIR).
var requiredScriptEnv = []string{"OP_PACKAGE_NAME", "OP_PACKAGE_VERSION", "OP_PLATFORM"}

// cmdRunScript: --root --rel binaries/<name>/<version> --job --script
// --timeout (0 < t <= 24h) and --env K=V (repeatable). Runs `sh ./<script>`
// with cwd <root>/<rel> through install.RunScript (own process group,
// SIGTERM then SIGKILL after 5 s, bounded log drain) under --timeout. Only
// binary packages have install scripts: a models/ rel is helper.bad_path.
// The environment is install.ScriptEnv: only its names are accepted;
// OP_PACKAGE_NAME and OP_PACKAGE_VERSION are required and must equal rel's
// name and version, OP_PLATFORM is required and must be this helper's
// platform (install.platform_mismatch otherwise, and always when the
// helper's platform is unknown); the clientcfg.EnvNames are the mirror
// entries, taken as given (the mirror hooks a caller leaves out are set
// empty); every other name may only be repeated with the value the helper
// computes.
//
// --job names the job whose staging directory <root>/.staging/<job> (which
// must exist as a real directory) holds the script's process group record
// while it runs (scriptcancel.go), for the cancel command. A run whose
// cancel mark exists already never starts the shell. EOF on stdin cancels
// too. Either cancel answers helper.cancelled.
//
// Answers {"exit":0,"log":"..."}; a failure carries "exit" (the shell's
// status, -1 when it did not exit by itself) and "log" as well.
func cmdRunScript(o *opts, stdin io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := checkRunScriptArgs(o); err != nil {
		return nil, err
	}
	dir := filepath.Join(o.root, filepath.FromSlash(o.rel))
	segs := strings.Split(o.rel, "/") // binaries/<name>/<version> (checkRel)
	env, err := scriptEnv(dir, segs[1], segs[2], o.env)
	if err != nil {
		return nil, err
	}
	if err := checkPackageDir(o.root, o.rel); err != nil {
		return nil, err
	}
	staging := stagingRel(o.job)
	if err := checkPackageDir(o.root, staging); err != nil {
		return nil, err
	}
	if cancelRequested(root, staging) {
		return nil, &failure{code: CodeCancelled, extra: answer{"exit": -1, "log": ""}}
	}
	defer removeScriptRecord(root, staging)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if stdin != nil {
		go func() {
			_, _ = io.Copy(io.Discard, stdin)
			cancel()
		}()
	}
	log := &install.TailBuffer{}
	err = install.RunScript(ctx, install.ScriptRun{
		Dir:     dir,
		Script:  "./" + o.script, // never read as an option of sh
		Env:     env,
		Timeout: o.timeout,
		Log:     log,
		Started: scriptStarted(root, staging),
	})
	if err == nil {
		return answer{"exit": 0, "log": log.String()}, nil
	}
	return nil, runScriptFailure(root, staging, err, log)
}

// checkRunScriptArgs checks run-script's --job, --rel (a binary package),
// --script and --timeout, in this order.
func checkRunScriptArgs(o *opts) error {
	if err := checkJob(o.job); err != nil {
		return err
	}
	kind, err := checkRel(o.rel)
	if err != nil {
		return err
	}
	if kind != pkgfmt.KindBinary {
		return fail(CodeBadPath)
	}
	if !pkgfmt.ValidDescriptorPath(o.script) {
		return fail(CodeBadPath)
	}
	if o.timeout <= 0 || o.timeout > maxScriptTimeout {
		return fail(CodeBadArgs)
	}
	return nil
}

// runScriptFailure is run-script's failure answer for the RunScript error
// err: the shell's exit status (-1 when it did not exit by itself), the log,
// and helper.cancelled for any cancel.
func runScriptFailure(root *os.Root, staging string, err error, log *install.TailBuffer) *failure {
	exit := -1
	if ee, ok := errors.AsType[*install.ScriptExitError](err); ok {
		exit = ee.Code
	}
	code := codeOf(err)
	// A cancel by EOF, by the mark seen at start, or by the cancel command
	// (which kills the group: the shell then ended by a signal).
	if errors.Is(err, context.Canceled) || errors.Is(err, errCancelMarked) || cancelRequested(root, staging) {
		code = CodeCancelled
	}
	return &failure{code: code, extra: answer{"exit": exit, "log": log.String()}}
}

// scriptEnv builds the script environment of the package name/version at
// dir from the --env values (see cmdRunScript).
func scriptEnv(dir, name, version string, given []string) ([]string, error) {
	vals, err := scriptEnvValues(given)
	if err != nil {
		return nil, err
	}
	if vals["OP_PACKAGE_NAME"] != name || vals["OP_PACKAGE_VERSION"] != version {
		return nil, fail(CodeBadArgs)
	}
	if plat := nativePlatform(); plat == "" || vals["OP_PLATFORM"] != plat {
		return nil, fail(install.CodePlatformMismatch)
	}
	var mirror []string
	for _, k := range clientcfg.EnvNames {
		if v, ok := vals[k]; ok {
			mirror = append(mirror, k+"="+v)
		}
	}
	env := install.ScriptEnv(dir, name, version, vals["OP_PLATFORM"], mirror)
	index := make(map[string]int, len(env))
	for i, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		index[k] = i
	}
	for k, v := range vals {
		i, known := index[k]
		if !known || env[i] != k+"="+v {
			return nil, fail(CodeBadArgs)
		}
	}
	return env, nil
}

// scriptEnvValues parses the --env K=V values: each must hold a "=" and name
// a variable once, and every requiredScriptEnv name must be set.
func scriptEnvValues(given []string) (map[string]string, error) {
	vals := map[string]string{}
	for _, kv := range given {
		k, v, ok := strings.Cut(kv, "=")
		if _, dup := vals[k]; !ok || dup {
			return nil, fail(CodeBadArgs)
		}
		vals[k] = v
	}
	for _, k := range requiredScriptEnv {
		if _, ok := vals[k]; !ok {
			return nil, fail(CodeBadArgs)
		}
	}
	return vals, nil
}

// cmdSealSnapshot: --root --rel and --entrypoint <path> (repeatable).
// install.SealAndSnapshot on <root>/<rel>: seal, snapshot, every entry point
// an executable regular file of it. Answers {"entries":[SnapshotEntry],
// "digest":"<install.SnapshotDigest>","stats":[StatKey]} -- stats are the
// hashes the snapshot just computed, a warm cache for the first verify.
func cmdSealSnapshot(o *opts, _ io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	_ = root.Close()
	if _, err := checkRel(o.rel); err != nil {
		return nil, err
	}
	for _, ep := range o.entrypoints {
		if !pkgfmt.ValidDescriptorPath(ep) {
			return nil, fail(CodeBadArgs)
		}
	}
	if err := checkPackageDir(o.root, o.rel); err != nil {
		return nil, err
	}
	cache := install.NewStatCache(nil)
	entries, err := install.SealAndSnapshot(filepath.Join(o.root, filepath.FromSlash(o.rel)), o.entrypoints, cache)
	if err != nil {
		return nil, err
	}
	return answer{"entries": entries, "digest": install.SnapshotDigest(entries), "stats": cache.Stats()}, nil
}

// decodePackage decodes a verify/remove header's entries for its mode:
// snapshot entries (install.ValidSnapshotEntries) or the archive file list
// of a package of kind (install.ValidRecordFiles, at least one file).
func decodePackage(h packageHeader, kind string) (snap []install.SnapshotEntry, files []install.RecordFile, err error) {
	switch h.Mode {
	case modeSnapshot:
		if err := strictDecode(h.Entries, &snap); err != nil {
			return nil, nil, err
		}
		// A package directory always holds something; an empty snapshot is
		// never one the agent took.
		if len(snap) == 0 || !install.ValidSnapshotEntries(snap) {
			return nil, nil, fail(CodeBadArgs)
		}
		return snap, nil, nil
	case modeArchive:
		var wire []archiveFile
		if err := strictDecode(h.Entries, &wire); err != nil {
			return nil, nil, err
		}
		files = make([]install.RecordFile, len(wire))
		for i, f := range wire {
			files[i] = install.RecordFile{RelPath: f.RelPath, Size: f.Size, SHA256: f.SHA256, Executable: f.Executable}
		}
		if len(files) == 0 || !install.ValidRecordFiles(kind, files) {
			return nil, nil, fail(CodeBadArgs)
		}
		return nil, files, nil
	}
	return nil, nil, fail(CodeBadArgs)
}

// cmdVerify: --root --rel; header {"mode":"snapshot"|"archive","entries":
// [...],"cache":[StatKey]}. Checks <root>/<rel> with the native code:
// install.VerifySnapshotPackage (snapshot) or install.VerifyArchivePackage
// (archive: today's tree rules, no symlinks), hashes from the cache while a
// file is unchanged. A completed check answers ok:true with
// {"verified":bool,"class":"" or the failure class,"rehashed":<files
// hashed>,"stats":[StatKey]} -- stats is the cache to hand back next time.
func cmdVerify(o *opts, stdin io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	_ = root.Close()
	kind, err := checkRel(o.rel)
	if err != nil {
		return nil, err
	}
	var h packageHeader
	if err := readHeader(stdin, &h); err != nil {
		return nil, err
	}
	snap, files, err := decodePackage(h, kind)
	if err != nil {
		return nil, err
	}
	cache := install.NewStatCache(h.Cache)
	if snap != nil {
		err = install.VerifySnapshotPackage(context.Background(), o.root, o.rel, snap, cache)
	} else {
		err = install.VerifyArchivePackage(o.root, o.rel, files, cache)
	}
	return answer{"verified": err == nil, "class": classOf(err), "rehashed": cache.Rehashed(), "stats": cache.Stats()}, nil
}

// classOf is a verification failure's class ("" for nil), "verification
// error" for a failure that carries none.
func classOf(err error) string {
	if err == nil {
		return ""
	}
	if rc, ok := errors.AsType[interface {
		error
		ReasonClass() string
	}](err); ok {
		return rc.ReasonClass()
	}
	return "verification error"
}

// cmdRemove: either --root --staging --job, which removes
// <root>/.staging/<job> (idempotent; answers {}), or --root --rel with
// header {"mode","entries"} (as verify, without cache), which removes the
// package at <root>/<rel> exactly as the native delete does for its mode:
// install.RemoveSnapshotPackage (unseal, entries in reverse path order,
// links as links, foreign entries kept: install.package_changed) or
// install.RemoveArchivePackage (listed files, then empty directories), or
// header {"mode":"tree"} (no entries), which removes the whole tree of a
// scripted install that never committed (removeTree). A package that is not
// there is removed already ({}). The in-use refusal is the Windows agent's.
func cmdRemove(o *opts, stdin io.Reader) (answer, error) {
	root, err := checkRoot(o.root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if o.staging {
		return removeStaging(root, o)
	}
	return removePackage(root, o, stdin)
}

// removeStaging is remove --staging --job: it removes <root>/.staging/<job>
// (idempotent) once .staging is a real directory or absent.
func removeStaging(root *os.Root, o *opts) (answer, error) {
	if o.rel != "" {
		return nil, fail(CodeBadArgs)
	}
	if err := checkJob(o.job); err != nil {
		return nil, err
	}
	if err := realDirsOrAbsent(root, install.StagingDir); err != nil {
		return nil, err
	}
	if err := root.RemoveAll(stagingRel(o.job)); err != nil {
		return nil, fail(install.CodeIOFailed)
	}
	return answer{}, nil
}

// removePackage is remove --rel: it removes the package at <root>/<rel> as
// its header's mode says (see cmdRemove).
func removePackage(root *os.Root, o *opts, stdin io.Reader) (answer, error) {
	if o.job != "" {
		return nil, fail(CodeBadArgs)
	}
	kind, err := checkRel(o.rel)
	if err != nil {
		return nil, err
	}
	var h packageHeader
	if err := readHeader(stdin, &h); err != nil {
		return nil, err
	}
	if len(h.Cache) != 0 {
		return nil, fail(CodeBadArgs)
	}
	if h.Mode == modeTree {
		return removeTree(root, o.rel, h)
	}
	snap, files, err := decodePackage(h, kind)
	if err != nil {
		return nil, err
	}
	if snap != nil {
		err = install.RemoveSnapshotPackage(root, o.rel, snap)
	} else {
		err = install.RemoveArchivePackage(root, o.rel, files)
	}
	if err != nil {
		return nil, err
	}
	return answer{}, nil
}

// removeTree is remove mode "tree": a scripted install that never committed
// (a failed or interrupted script, so no snapshot) is removed whole with
// install.RemoveInterruptedPackage, the native reconcile's own removal. The
// header carries nothing but the mode. A linked or non-directory parent
// component is helper.bad_path; a package that is not there is {}.
func removeTree(root *os.Root, rel string, h packageHeader) (answer, error) {
	if len(h.Entries) != 0 {
		return nil, fail(CodeBadArgs)
	}
	switch _, err := install.RemoveInterruptedPackage(root, rel, nil); {
	case errors.Is(err, install.ErrInstalledUnexpectedFile):
		return nil, fail(CodeBadPath)
	case err != nil:
		return nil, err
	}
	return answer{}, nil
}

// setupStatePath is the state file mirror-setup writes (in a WSL distro, the
// distro's own /etc); a package var so a test can point it elsewhere.
var setupStatePath = "/etc/op-ai-mirror/state.json"

// maxSetupStateBytes bounds the setup state mirror-config passes on; a larger
// file is reported as null (the whole answer must stay within the agent's
// install.WSLAnswerMax).
const maxSetupStateBytes = 64 << 10

// maxClientConfigBytes bounds each file mirror-config writes.
const maxClientConfigBytes = 64 << 10

// cmdMirrorConfig: header {"pip_conf":"...","uv_toml":"..."} or
// {"remove":true}. Writes $HOME/.config/pip/pip.conf and
// $HOME/.config/uv/uv.toml of the running user with clientcfg.WriteManaged
// (each content must start with the clientcfg.Marker line, so the agent keeps
// owning what it writes), or removes them with clientcfg.RemoveManaged. A
// file the user owns is never touched. It takes no --root and ignores the
// one WSLTarget.Call adds. Answers {"files":[{"name":"pip.conf","state"},
// {"name":"uv.toml","state"}],"setup":<the setup state, or null>}: the
// state file of mirror-setup verbatim when it is valid JSON, else null.
func cmdMirrorConfig(_ *opts, stdin io.Reader) (answer, error) {
	var h mirrorConfigHeader
	if err := readHeader(stdin, &h); err != nil {
		return nil, err
	}
	if err := checkMirrorConfig(h); err != nil {
		return nil, err
	}
	home, err := userHome()
	if err != nil {
		return nil, err
	}
	targets := []struct {
		name, path string
		content    string
	}{
		{"pip.conf", filepath.Join(home, ".config", "pip", "pip.conf"), h.PipConf},
		{"uv.toml", filepath.Join(home, ".config", "uv", "uv.toml"), h.UVToml},
	}
	files := make([]clientcfg.FileStatus, 0, len(targets))
	for _, f := range targets {
		var st clientcfg.FileState
		var err error
		if h.Remove {
			st, err = clientcfg.RemoveManaged(f.path)
		} else {
			st, err = clientcfg.WriteManaged(f.path, []byte(f.content))
		}
		if err != nil {
			return nil, fail(install.CodeIOFailed)
		}
		files = append(files, clientcfg.FileStatus{Name: f.name, State: st})
	}
	return answer{"files": files, "setup": readSetupState()}, nil
}

// checkMirrorConfig requires either remove alone or both contents, each
// starting with the marker line and at most maxClientConfigBytes long.
func checkMirrorConfig(h mirrorConfigHeader) error {
	if h.Remove {
		if h.PipConf != "" || h.UVToml != "" {
			return fail(CodeBadArgs)
		}
		return nil
	}
	for _, c := range []string{h.PipConf, h.UVToml} {
		if !strings.HasPrefix(c, clientcfg.Marker+"\n") || len(c) > maxClientConfigBytes {
			return fail(CodeBadArgs)
		}
	}
	return nil
}

// userHome is the running user's home: $HOME, else the account's. It must
// be an absolute path other than /, or nothing is written.
func userHome() (string, error) {
	home := os.Getenv("HOME")
	if home == "" {
		if u, err := user.Current(); err == nil {
			home = u.HomeDir
		}
	}
	if !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return "", fail(install.CodeIOFailed)
	}
	return home, nil
}

// readSetupState is the setup state for mirror-config's answer: the file's
// JSON verbatim, nil (null) when it is absent, unreadable, too large or not
// valid JSON. Its schema is mirror-setup's, not read here.
func readSetupState() json.RawMessage {
	f, err := os.Open(setupStatePath)
	if err != nil {
		return nil
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSetupStateBytes+1))
	if err != nil || len(raw) > maxSetupStateBytes || !json.Valid(raw) {
		return nil
	}
	return json.RawMessage(raw)
}
