// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/files"
	"op-ai-server-agent/internal/transfer"
	"strings"
)

// maxFilesURLBytes bounds a files entry's URL (the gateway's limit).
const maxFilesURLBytes = 2048

// filesSpec is a files prefill entry: the file's URL and, optionally, its
// SHA-256 (the admin's hash, checked by whoever fetches the file).
type filesSpec struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

// parseFilesSpec reads a files spec by the gateway's rules: a JSON object of
// only url and sha256; the URL absolute https without userinfo, query or
// fragment, at most 2048 bytes, with a file path (filesPath); the hash 64 hex
// digits, returned lower-case.
func parseFilesSpec(spec string) (filesSpec, bool) {
	var s filesSpec
	if !decodeStrict(spec, &s) || len(s.URL) > maxFilesURLBytes || !httpsURL(s.URL) {
		return filesSpec{}, false
	}
	if s.SHA256 != "" {
		s.SHA256 = strings.ToLower(s.SHA256)
		if len(s.SHA256) != 64 || !isLowerHex(s.SHA256) {
			return filesSpec{}, false
		}
	}
	return s, true
}

// httpsURL reports whether v is an absolute https URL without userinfo,
// query or fragment whose path is a file path (filesPath).
func httpsURL(v string) bool {
	u, err := url.Parse(v)
	return err == nil && !strings.ContainsAny(v, "?# ") && u.Scheme == "https" && u.Hostname() != "" &&
		u.User == nil && u.RawQuery == "" && u.Fragment == "" && filesPath(u.Path)
}

// filesPath reports whether a decoded URL path names a file the way the
// files adapter accepts one below its base: "/" and segments none of which
// is empty, "." or "..", without a control character or "?". (The adapter
// refuses any other path, which would only fail the entry later.)
func filesPath(p string) bool {
	rest, ok := strings.CutPrefix(p, "/")
	if !ok || strings.ContainsFunc(rest, func(c rune) bool { return c < 0x20 || c == 0x7f || c == '?' }) {
		return false
	}
	for seg := range strings.SplitSeq(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// filesSource returns the files source of sources whose base URL (trailing
// "/" trimmed) is the longest prefix of rawURL followed by "/", and the rest
// of rawURL after it (escaped, never empty); "" when no source covers it.
func filesSource(sources []transfer.MirrorRouteSource, rawURL string) (name, rest string) {
	best := -1
	for _, s := range sources {
		if s.Type != typeFiles {
			continue
		}
		base := strings.TrimSuffix(s.Config[files.BaseURLField], "/")
		r, ok := strings.CutPrefix(rawURL, base+"/")
		if base == "" || !ok || r == "" || len(base) <= best {
			continue
		}
		best, name, rest = len(base), s.Name, r
	}
	return name, rest
}

// filesEntry prefills a files entry: one GET of the file below the covering
// source on the endpoint, with the expected hash when the spec has one. It
// reports the decoded path below the source.
func (r *Runner) filesEntry(ctx context.Context, env *entryEnv, e transfer.MirrorPrefillEntry) string {
	spec, ok := parseFilesSpec(e.Spec)
	if !ok {
		r.log.Debug("mirror: prefill files spec refused", "run", env.run.RunID, "entry", e.Index)
		return codeSpecInvalid
	}
	src, rest := filesSource(env.run.Sources, spec.URL)
	if src == "" {
		return codeNoSource
	}
	path, err := url.PathUnescape(rest)
	if err != nil {
		return codeSpecInvalid
	}
	if env.base == nil {
		r.log.Warn("mirror: prefill entry cannot be resolved", "run", env.run.RunID, "entry", e.Index, "reason", "the internal endpoint URL is not usable")
		return codeUpstreamFailed
	}
	var header http.Header
	if spec.SHA256 != "" {
		header = http.Header{mirror.HeaderExpectSHA256: {spec.SHA256}}
	}
	holder, code := r.fetchArtifact(ctx, env.run.RunID, env.base.String()+src+"/"+rest, header)
	if code != "" {
		return code
	}
	env.arts.add(src, holder, path)
	return ""
}
