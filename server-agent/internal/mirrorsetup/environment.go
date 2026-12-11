// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"errors"
	"io"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

// The block --hf appends to /etc/environment.
const (
	envBlockBegin = "# BEGIN op-ai-server-agent mirror"
	envBlockEnd   = "# END op-ai-server-agent mirror"
	// environmentMode is the mode of an /etc/environment mirror-setup
	// creates; an existing file keeps its own.
	environmentMode = 0o644
)

// environmentNames are the variables of the block; an operator's own line
// setting one of them keeps the file out of mirror-setup's hands.
var environmentNames = []string{"HF_ENDPOINT", "HF_HUB_DISABLE_XET"}

// environmentBlock is the block for hf on the forwarder's port: the lines of
// clientcfg.Env that belong to the Hugging Face source, between the markers.
func environmentBlock(port int, hf string) string {
	var b strings.Builder
	b.WriteString(envBlockBegin + "\n")
	for _, kv := range clientcfg.Env(clientcfg.Profile{Host: "127.0.0.1", Port: port, HF: hf}) {
		if name, _, _ := strings.Cut(kv, "="); slices.Contains(environmentNames, name) {
			b.WriteString(kv + "\n")
		}
	}
	b.WriteString(envBlockEnd + "\n")
	return b.String()
}

// stripBlock removes the lines from the begin marker to the end marker
// (both included) and keeps every other line byte for byte. Without a
// complete block it returns content unchanged.
func stripBlock(content string) (string, bool) {
	before, after, found := splitBlock(content)
	return before + after, found
}

// splitBlock is stripBlock returning the text before and after the block.
func splitBlock(content string) (before, after string, found bool) {
	lines := strings.SplitAfter(content, "\n")
	begin := -1
	for i, l := range lines {
		switch strings.TrimRight(l, "\r\n") {
		case envBlockBegin:
			if begin < 0 {
				begin = i
			}
		case envBlockEnd:
			if begin >= 0 {
				return strings.Join(lines[:begin], ""), strings.Join(lines[i+1:], ""), true
			}
		}
	}
	return content, "", false
}

// validEnvironmentBackup accepts "" and a backup of /etc/environment: its
// name below the backup directory, numbered when an earlier one was kept.
func validEnvironmentBackup(backup string) bool {
	if !validBackup(backup) {
		return false
	}
	name := path.Base(backup)
	if backup == "" || name == "environment" {
		return true
	}
	num, ok := strings.CutPrefix(name, "environment.")
	_, err := strconv.ParseUint(num, 10, 8)
	return ok && err == nil
}

// loneMarker reports whether a marker line of the block is in content (used
// when stripBlock found no complete block).
func loneMarker(content string) bool {
	for l := range strings.SplitSeq(content, "\n") {
		if l = strings.TrimRight(l, "\r"); l == envBlockBegin || l == envBlockEnd {
			return true
		}
	}
	return false
}

// operatorSetting returns the name of a variable of the block that a line
// of content sets.
func operatorSetting(content string) (string, bool) {
	for l := range strings.SplitSeq(content, "\n") {
		l = strings.TrimSpace(l)
		l = strings.TrimSpace(strings.TrimPrefix(l, "export "))
		for _, name := range environmentNames {
			if rest, ok := strings.CutPrefix(l, name); ok && strings.HasPrefix(strings.TrimSpace(rest), "=") {
				return name, true
			}
		}
	}
	return "", false
}

// writeEnvironment appends the Hugging Face block to /etc/environment. It
// leaves the file alone (with a warning) when it is a link or the operator
// sets the variables themselves. Order: back up the file, journal the entry
// in the state, then replace the file.
func (s *setup) writeEnvironment(st *state, f flags) error {
	dst := s.abs(environmentPath)
	fi, old, ok, err := s.readEnvironment(dst)
	if err != nil || !ok {
		return err
	}
	rest, found := stripBlock(string(old))
	if !found && loneMarker(rest) {
		s.say("warning: the mirror block in %s is incomplete (one marker line is missing); not changed", environmentPath)
		return nil
	}
	if name, ok := operatorSetting(rest); ok {
		s.say("warning: %s is already set in %s; not changed", name, environmentPath)
		return nil
	}
	entry := &envEntry{Created: fi == nil}
	if rest != "" && !strings.HasSuffix(rest, "\n") {
		rest += "\n"
		entry.NewlineAdded = true
	}
	if fi != nil {
		if entry.Backup, err = s.backupName(environmentPath); err != nil {
			return err
		}
	}
	// Journal first: a backup that was never made is tolerated by restore.
	st.Environment = entry
	if err := s.writeState(st, false); err != nil {
		st.Environment = nil
		return err
	}
	if entry.Backup != "" {
		if err := copyFile(dst, s.abs(entry.Backup)); err != nil {
			return err
		}
	}
	if err := s.replaceEnvironment(rest+environmentBlock(f.port, f.hf), fi); err != nil {
		return err
	}
	s.say("wrote %s", environmentPath)
	return nil
}

// readEnvironment reads the file at dst (nil info and content when it does
// not exist). ok is false, with a warning said, when the file is a link or
// not a regular file and must be left alone.
func (s *setup) readEnvironment(dst string) (fi os.FileInfo, old []byte, ok bool, err error) {
	fi, err = os.Lstat(dst)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil, true, nil
	case err != nil:
		return nil, nil, false, err
	case fi.Mode()&os.ModeSymlink != 0:
		s.say("warning: %s is a symlink; not changed", environmentPath)
		return fi, nil, false, nil
	case !fi.Mode().IsRegular():
		s.say("warning: %s is not a regular file; not changed", environmentPath)
		return fi, nil, false, nil
	}
	old, err = os.ReadFile(dst)
	return fi, old, err == nil, err
}

// copyFile copies src to a new root-only file dst. A failed copy removes
// dst again: a partial backup would later be kept as "the earlier file".
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return createRootOnly(dst, func(out *os.File) error {
		_, err := io.Copy(out, in)
		return err
	})
}

// writeNewFile writes content to a new root-only file dst, removed again
// when the write fails.
func writeNewFile(dst string, content []byte) error {
	return createRootOnly(dst, func(out *os.File) error {
		_, err := out.Write(content)
		return err
	})
}

// createRootOnly creates dst (0600, never replacing a file there), fills it
// with fill and fsyncs it; on any failure the file it created goes again.
func createRootOnly(dst string, fill func(*os.File) error) error {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := errors.Join(fill(out), out.Sync(), out.Close()); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

// replaceEnvironment atomically replaces /etc/environment with content,
// keeping the mode, uid and gid of the file it replaces (fi, nil for none:
// 0644, root).
func (s *setup) replaceEnvironment(content string, fi os.FileInfo) error {
	return s.replaceFile(environmentPath, content, fi, environmentMode)
}

// replaceExisting is replaceFile for a file that exists (fi), which keeps
// its own mode.
func (s *setup) replaceExisting(hostPath, content string, fi os.FileInfo) error {
	return s.replaceFile(hostPath, content, fi, fi.Mode().Perm())
}

// replaceFile atomically replaces the file at hostPath with content (a temp
// file in its directory, fsynced, renamed), keeping the mode, uid and gid of
// the file it replaces (fi; nil for none: mode, root).
func (s *setup) replaceFile(hostPath, content string, fi os.FileInfo, mode os.FileMode) error {
	if _, err := s.ensureDir(path.Dir(hostPath), systemDirMode, false); err != nil {
		return err
	}
	name, err := s.writeTemp(hostPath, content, fi, mode)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(name) }()
	return renameFile(name, s.abs(hostPath))
}

// renameFile is os.Rename; a test replaces it to make the replacement of a
// file fail (a full disk, a read-only remount).
var renameFile = os.Rename

// writeTemp writes content to a new temp file next to hostPath (fsynced)
// with the mode, uid and gid of fi (nil: mode, root) and returns its name;
// the caller removes it (a failed write removes it itself).
func (s *setup) writeTemp(hostPath, content string, fi os.FileInfo, mode os.FileMode) (string, error) {
	tmp, err := os.CreateTemp(s.abs(path.Dir(hostPath)), "."+path.Base(hostPath)+".tmp-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(content)
	serr := tmp.Sync()
	err = errors.Join(werr, serr, tmp.Close())
	if err == nil && fi != nil {
		mode = fi.Mode().Perm()
		err = chownAs(name, fi)
	}
	if err == nil {
		err = os.Chmod(name, mode)
	}
	if err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

// restoreEnvironment deletes the block from /etc/environment (every other
// line stays byte for byte; a final newline mirror-setup added and a file it
// created go with it) and then the backup. Without a block the file is not
// touched, and the backup is kept when the file differs from it. An entry
// may describe a change that never happened, so a missing file or backup is
// fine.
func (s *setup) restoreEnvironment(e envEntry) error {
	dst := s.abs(environmentPath)
	fi, err := os.Lstat(dst)
	found := false
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case fi.Mode().IsRegular():
		if found, err = s.stripEnvironment(e, dst, fi); err != nil {
			return err
		}
	}
	return s.dropBackup(environmentPath, e.Backup, found, "mirror block")
}

// dropBackup deletes the backup of the file at hostPath after its restore
// (found: the restore found what mirror-setup had added). Without that the
// backup is kept when the file differs from it (what stands for the
// operator's own edit). No backup ("") is fine, and so is a missing one.
func (s *setup) dropBackup(hostPath, backup string, found bool, what string) error {
	if backup == "" {
		return nil
	}
	if !found && s.backupDiffers(backup, s.abs(hostPath)) {
		s.say("kept the earlier %s at %s (no %s found in %s)", hostPath, backup, what, hostPath)
		return nil
	}
	if err := os.Remove(s.abs(backup)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// stripEnvironment removes the block from the file at dst (fi), reporting
// whether there was one.
func (s *setup) stripEnvironment(e envEntry, dst string, fi os.FileInfo) (bool, error) {
	raw, err := os.ReadFile(dst)
	if err != nil {
		return false, err
	}
	before, after, found := splitBlock(string(raw))
	if !found {
		return false, nil
	}
	// The separator newline went in before the block: it goes only when the
	// block was the last thing in the file.
	if e.NewlineAdded && after == "" {
		before = strings.TrimSuffix(before, "\n")
	}
	rest := before + after
	if e.Created && rest == "" {
		if err := os.Remove(dst); err != nil {
			return false, err
		}
		s.say("removed %s", environmentPath)
		return true, nil
	}
	if err := s.replaceEnvironment(rest, fi); err != nil {
		return false, err
	}
	s.say("removed the mirror block from %s", environmentPath)
	return true, nil
}

// backupDiffers reports whether the backup exists and its bytes differ from
// the file at dst (or dst is gone).
func (s *setup) backupDiffers(backup, dst string) bool {
	bk, err := os.ReadFile(s.abs(backup))
	if err != nil {
		return false
	}
	cur, err := os.ReadFile(dst)
	return err != nil || string(cur) != string(bk)
}
