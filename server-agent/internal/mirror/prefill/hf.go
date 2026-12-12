// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/huggingface"
	"op-ai-server-agent/internal/transfer"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxHFPatterns bounds the include and exclude lists, maxHFPatternBytes
	// one pattern (the gateway's limits).
	maxHFPatterns     = 32
	maxHFPatternBytes = 200
	// maxTreePages bounds the pages of a repository listing.
	maxTreePages = 1000
)

// hfSpec is a huggingface prefill entry: the repository, its type ("model"
// or "dataset", default model), the revision (default main) and the fnmatch
// patterns selecting its files.
type hfSpec struct {
	Repo     string   `json:"repo"`
	RepoType string   `json:"repo_type"`
	Revision string   `json:"revision"`
	Include  []string `json:"include"`
	Exclude  []string `json:"exclude"`
}

// parseHFSpec reads a huggingface spec by the gateway's rules: a JSON object
// of only the spec's keys, a valid repository and revision, 1..32 include
// and 0..32 exclude patterns of 1..200 bytes of printable text.
func parseHFSpec(spec string) (hfSpec, bool) {
	var s hfSpec
	if !decodeStrict(spec, &s) {
		return hfSpec{}, false
	}
	if s.RepoType == "" {
		s.RepoType = "model"
	}
	if s.Revision == "" {
		s.Revision = "main"
	}
	if !huggingface.ValidRepo(s.Repo) || !huggingface.ValidRevision(s.Revision) ||
		(s.RepoType != "model" && s.RepoType != "dataset") {
		return hfSpec{}, false
	}
	if len(s.Include) == 0 || len(s.Include) > maxHFPatterns || len(s.Exclude) > maxHFPatterns {
		return hfSpec{}, false
	}
	return s, validPatterns(s.Include) && validPatterns(s.Exclude)
}

func validPatterns(list []string) bool {
	for _, p := range list {
		if p == "" || len(p) > maxHFPatternBytes || !utf8.ValidString(p) || strings.ContainsFunc(p, unicode.IsControl) {
			return false
		}
	}
	return true
}

// kind is the API path kind of the spec's repository type.
func (s hfSpec) kind() string {
	if s.RepoType == "dataset" {
		return huggingface.KindDatasets
	}
	return huggingface.KindModels
}

// hfFetch is one huggingface entry in progress.
type hfFetch struct {
	r      *Runner
	env    *entryEnv
	src    string
	srcURL string // <base><src>/
	kind   string
	repo   string
}

// hfEntry prefills a huggingface entry from the type's primary source: the
// revision's commit, the recursive listing at that commit (every page), then
// every listed file some include pattern and no exclude pattern matches. It
// reports the revision document (for a revision without "/"), the listing
// pages and the files, and progress after each file. Every file is tried;
// the entry fails with the first failure's code.
func (r *Runner) hfEntry(ctx context.Context, env *entryEnv, e transfer.MirrorPrefillEntry) string {
	spec, ok := parseHFSpec(e.Spec)
	if !ok {
		r.log.Debug("mirror: prefill huggingface spec refused", "run", env.run.RunID, "entry", e.Index)
		return codeSpecInvalid
	}
	src := primarySource(env.run.Sources, typeHF)
	if src == "" {
		return codeNoSource
	}
	if env.base == nil {
		r.log.Warn("mirror: prefill entry cannot be resolved", "run", env.run.RunID, "entry", e.Index, "reason", "the internal endpoint URL is not usable")
		return codeUpstreamFailed
	}
	h := &hfFetch{r: r, env: env, src: src, srcURL: env.base.String() + src + "/", kind: spec.kind(), repo: spec.Repo}
	sha, code := h.commit(ctx, spec.Revision)
	if code != "" {
		return code
	}
	paths, code := h.listing(ctx, sha)
	if code != "" {
		return code
	}
	files := selectFiles(paths, spec.Include, spec.Exclude)
	if len(files) == 0 {
		return codeNoMatch
	}
	return h.fetchFiles(ctx, sha, files)
}

// commit reads the revision document and returns its commit id.
func (h *hfFetch) commit(ctx context.Context, rev string) (sha, code string) {
	u := h.srcURL + "api/" + h.kind + "/" + h.repo + "/revision/" + url.PathEscape(rev)
	ans, code := h.r.fetchDoc(ctx, h.env.run.RunID, u, nil, 0)
	if code != "" {
		return "", code
	}
	var doc struct {
		SHA string `json:"sha"`
	}
	if json.Unmarshal(ans.body, &doc) != nil || !isCommit(doc.SHA) {
		h.r.log.Debug("mirror: prefill revision document without a commit id", "run", h.env.run.RunID, "repo", h.repo)
		return "", codeUpstreamFailed
	}
	if !strings.Contains(rev, "/") {
		// A revision with "/" is not reported: its key holds the slashes
		// unescaped, so a fill could not request it again.
		h.env.arts.add(h.src, ans.header.Get(mirror.HeaderHolder), huggingface.RevisionKey(h.kind, h.repo, rev))
	}
	return doc.SHA, ""
}

// errBadNext: a listing page names a next page this prefill does not
// follow.
var errBadNext = errors.New("prefill: unusable next page link")

// listing reads the recursive listing of the repository at sha, following
// each page's rel="next" link (only to the same listing on the endpoint, at
// most maxTreePages pages, never back to a page already read), reports every
// page read under the store key of the URL followed, and returns the listed
// file paths. A listing that cannot be read to its end is upstream_failed.
func (h *hfFetch) listing(ctx context.Context, sha string) ([]string, string) {
	first, err := url.Parse(h.srcURL + "api/" + h.kind + "/" + h.repo + "/tree/" + sha + "?" + huggingface.TreeQuery{Recursive: true}.Encode())
	if err != nil {
		return nil, codeUpstreamFailed
	}
	listPath := first.EscapedPath()
	seen := map[string]bool{}
	var paths []string
	next := first
	for range maxTreePages {
		key, err := h.pageKey(next, listPath, sha)
		if err != nil {
			h.r.log.Debug("mirror: prefill listing names an unusable next page", "run", h.env.run.RunID, "repo", h.repo)
			return nil, codeUpstreamFailed
		}
		if seen[key] {
			// A page names one already read: the listing loops and would
			// never be complete.
			h.r.log.Debug("mirror: prefill listing loops back to a page already read", "run", h.env.run.RunID, "repo", h.repo)
			return nil, codeUpstreamFailed
		}
		seen[key] = true
		ans, code := h.r.fetchDoc(ctx, h.env.run.RunID, next.String(), nil, 0)
		if code != "" {
			return nil, code
		}
		h.env.arts.add(h.src, ans.header.Get(mirror.HeaderHolder), key)
		files, err := treeFiles(ans.body)
		if err != nil {
			h.r.log.Debug("mirror: prefill listing page is not a tree page", "run", h.env.run.RunID, "repo", h.repo)
			return nil, codeUpstreamFailed
		}
		paths = append(paths, files...)
		link, found, err := nextLink(ans.header.Get("Link"), ans.url)
		if err != nil {
			h.r.log.Debug("mirror: prefill listing names an unusable next page", "run", h.env.run.RunID, "repo", h.repo)
			return nil, codeUpstreamFailed
		}
		if !found {
			return paths, ""
		}
		next = link
	}
	h.r.log.Warn("mirror: prefill listing has more pages than followed", "run", h.env.run.RunID, "repo", h.repo, "pages", maxTreePages)
	return nil, codeUpstreamFailed
}

// pageKey is the store key of the listing page at u: u must be the listing
// at listPath on the endpoint, with a usable tree query.
func (h *hfFetch) pageKey(u *url.URL, listPath, sha string) (string, error) {
	if u.Scheme != h.env.base.Scheme || u.Host != h.env.base.Host || u.EscapedPath() != listPath {
		return "", errBadNext
	}
	q, ok := huggingface.ParseTreeQuery(u.Query())
	if !ok {
		return "", errBadNext
	}
	return huggingface.TreeKey(h.kind, h.repo, sha, "", q), nil
}

// nextLink returns the rel="next" target of a Link header resolved against
// pageURL; found is false when the header names none.
func nextLink(link string, pageURL *url.URL) (next *url.URL, found bool, err error) {
	for part := range strings.SplitSeq(link, ",") {
		target, params, ok := strings.Cut(strings.TrimSpace(part), ">")
		target, isRef := strings.CutPrefix(target, "<")
		if !ok || !isRef || !relNext(params) {
			continue
		}
		ref, err := url.Parse(target)
		if err != nil {
			return nil, false, errBadNext
		}
		return pageURL.ResolveReference(ref), true, nil
	}
	return nil, false, nil
}

// relNext reports whether Link parameters name rel="next".
func relNext(params string) bool {
	isNext := func(rel string) bool { return strings.EqualFold(rel, "next") }
	for p := range strings.SplitSeq(params, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		if strings.EqualFold(strings.TrimSpace(k), "rel") && slices.ContainsFunc(strings.Fields(strings.Trim(strings.TrimSpace(v), `"`)), isNext) {
			return true
		}
	}
	return false
}

// treeFiles returns the paths of the files of a tree page.
func treeFiles(page []byte) ([]string, error) {
	var entries []struct {
		Type string `json:"type"`
		Path string `json:"path"`
	}
	if err := json.Unmarshal(page, &entries); err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.Type == "file" && e.Path != "" {
			out = append(out, e.Path)
		}
	}
	return out, nil
}

// selectFiles keeps the paths some include pattern and no exclude pattern
// matches, each once, in listing order.
func selectFiles(paths, include, exclude []string) []string {
	matchAny := func(patterns []string, p string) bool {
		return slices.ContainsFunc(patterns, func(pat string) bool { return fnmatch(pat, p) })
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		if seen[p] || !matchAny(include, p) || matchAny(exclude, p) {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// fetchFiles downloads every file at sha, reporting each stored one and
// progress after each, and returns the first failure's code.
func (h *hfFetch) fetchFiles(ctx context.Context, sha string, files []string) string {
	first := ""
	for _, p := range files {
		if ctx.Err() != nil {
			return ""
		}
		key := huggingface.ResolveKey(h.kind, h.repo, sha, p)
		holder, code := h.r.fetchArtifact(ctx, h.env.run.RunID, h.srcURL+escapeSegments(key), nil)
		if ctx.Err() != nil {
			return ""
		}
		if code == "" {
			h.env.arts.add(h.src, holder, key)
		} else if first == "" {
			first = code
		}
		if !h.env.fileDone() {
			return first // over the report bound: the run ends
		}
	}
	return first
}

// escapeSegments escapes every segment of a decoded path.
func escapeSegments(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// isCommit reports whether s is a commit id: 40 lower-case hex digits.
func isCommit(s string) bool { return len(s) == 40 && isLowerHex(s) }

func isLowerHex(s string) bool {
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
