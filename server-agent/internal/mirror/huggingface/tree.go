// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package huggingface

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"op-ai-server-agent/internal/mirror"
	"op-ai-server-agent/internal/mirror/store"
	"path"
	"slices"
	"strconv"
	"strings"
)

const (
	// maxCursor bounds a tree cursor; maxLimit is the largest page size.
	// The hub's cursors are base64 of base64 of a JSON object naming the
	// last file and the tree oid, plus a page counter: they grow with the
	// file name and exceed a few hundred bytes for a deep path; 2048 holds
	// both encodings of an ASCII path up to the 1024-byte request limit. A
	// page key with such a cursor may pass
	// the store's 1024-byte list bound: it is stored and served, but the
	// cache browser does not list it (it is counted in matched).
	maxCursor = 2048
	maxLimit  = 1000
)

// maxPages bounds the pages of one directory followed for a file. A
// variable only so a test can lower it.
var maxPages = 1000

// TreeQuery is the canonical query of a tree page: recursive and expand are
// always sent, the cursor and the limit only when set ("" and 0 = absent).
type TreeQuery struct {
	Recursive, Expand bool
	Cursor            string
	Limit             int
}

// Encode is the canonical query string (sorted, url.Values.Encode).
func (q TreeQuery) Encode() string {
	v := url.Values{}
	v.Set("recursive", strconv.FormatBool(q.Recursive))
	v.Set("expand", strconv.FormatBool(q.Expand))
	if q.Cursor != "" {
		v.Set("cursor", q.Cursor)
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	return v.Encode()
}

// RevisionKey is the store key of the revision document of repo at rev
// (without a query): "api/<kind>/<repo>/revision/<rev>".
func RevisionKey(kind, repo, rev string) string {
	return "api/" + kind + "/" + repo + "/revision/" + rev
}

// TreeKey is the store key of a tree page of repo at commit sha:
// "api/<kind>/<repo>/tree/<sha>[/<dir>]?<canonical query>", dir decoded.
func TreeKey(kind, repo, sha, dir string, q TreeQuery) string {
	return treePath(kind, repo, sha, dir, false) + "?" + q.Encode()
}

// ResolveKey is the store key of a file of repo at commit sha:
// "[datasets/]<repo>/resolve/<sha>/<path>", path decoded.
func ResolveKey(kind, repo, sha, filePath string) string {
	return repoPrefix(kind) + repo + "/resolve/" + sha + "/" + filePath
}

// repoPrefix is the path prefix of a repo kind's file routes.
func repoPrefix(kind string) string {
	if kind == KindDatasets {
		return KindDatasets + "/"
	}
	return ""
}

// treePath is the path of a tree page without a query, dir escaped when
// escaped is set.
func treePath(kind, repo, sha, dir string, escaped bool) string {
	p := "api/" + kind + "/" + repo + "/tree/" + sha
	if dir == "" {
		return p
	}
	if escaped {
		dir = escapePath(dir)
	}
	return p + "/" + dir
}

// ParseTreeQuery reads the tree parameters of q, ignoring any other: the
// booleans in any case of true/false/1/0, a cursor of at most 2048 printable
// bytes, a limit of 1..1000. A repeated or malformed parameter is refused.
// The prefill derives the store key of a page it followed with it.
func ParseTreeQuery(q url.Values) (TreeQuery, bool) {
	var out TreeQuery
	var ok bool
	if out.Recursive, ok = boolParam(q, "recursive"); !ok {
		return TreeQuery{}, false
	}
	if out.Expand, ok = boolParam(q, "expand"); !ok {
		return TreeQuery{}, false
	}
	if out.Cursor, ok = single(q, "cursor"); !ok || len(out.Cursor) > maxCursor || !printable(out.Cursor) {
		return TreeQuery{}, false
	}
	limit, ok := single(q, "limit")
	if !ok {
		return TreeQuery{}, false
	}
	if limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n < 1 || n > maxLimit {
			return TreeQuery{}, false
		}
		out.Limit = n
	}
	return out, true
}

// single returns the one value of name in q ("" when absent); a repeated
// parameter is not ok.
func single(q url.Values, name string) (string, bool) {
	vs := q[name]
	switch len(vs) {
	case 0:
		return "", true
	case 1:
		return vs[0], true
	}
	return "", false
}

// boolParam reads name as a boolean (absent = false).
func boolParam(q url.Values, name string) (bool, bool) {
	v, ok := single(q, name)
	if !ok {
		return false, false
	}
	return parseBool(v)
}

// parseBool accepts any case of true/false and 1/0; "" is false.
func parseBool(v string) (bool, bool) {
	switch strings.ToLower(v) {
	case "true", "1":
		return true, true
	case "false", "0", "":
		return false, true
	}
	return false, false
}

// printable reports whether v has only bytes 0x21..0x7e.
func printable(v string) bool {
	for i := range len(v) {
		if c := v[i]; c <= ' ' || c >= 0x7f {
			return false
		}
	}
	return true
}

// errBadNextLink: a stored page names a next page whose URL or query is
// unusable, so the listing cannot be continued.
var errBadNextLink = fmt.Errorf("%w: tree page names an unusable next page", mirror.ErrUpstream)

// nextTreeQuery returns the tree query of the rel="next" URL of a stored
// Link header (the upstream's absolute one or a peer's relative one,
// whatever its host): only the tree parameters are kept. found is false
// when the header names no next page; a next page whose URL or tree
// parameters do not parse is errBadNextLink.
func nextTreeQuery(link string) (q TreeQuery, found bool, err error) {
	for part := range strings.SplitSeq(link, ",") {
		target, params, ok := strings.Cut(strings.TrimSpace(part), ">")
		target, isRef := strings.CutPrefix(target, "<")
		if !ok || !isRef || !relNext(params) {
			continue
		}
		u, err := url.Parse(target)
		if err != nil {
			return TreeQuery{}, false, errBadNextLink
		}
		if q, ok = ParseTreeQuery(u.Query()); !ok {
			return TreeQuery{}, false, errBadNextLink
		}
		return q, true, nil
	}
	return TreeQuery{}, false, nil
}

// relNext reports whether Link parameters name rel="next".
func relNext(params string) bool {
	for p := range strings.SplitSeq(params, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		isNext := func(rel string) bool { return strings.EqualFold(rel, "next") }
		if strings.EqualFold(k, "rel") && slices.ContainsFunc(strings.Fields(strings.Trim(v, `"`)), isNext) {
			return true
		}
	}
	return false
}

// nextLink is the Link header of a tree answer pointing at the next page:
// absolute below base when the request carried a valid one, else a
// query-only reference that resolves against the request URL.
func (h *handler) nextLink(r *http.Request, rt route, sha string, next TreeQuery) string {
	ref := "?" + next.Encode()
	if base, ok := mirror.ValidBase(r.Header.Get(mirror.HeaderBase), h.env.Source.Name); ok {
		ref = base + treePath(rt.kind, rt.repo, sha, rt.rest, true) + ref
	}
	return "<" + ref + `>; rel="next"`
}

// stripXetHash is the transform of a fetched tree page: it drops xetHash
// from every entry. huggingface_hub downloads a file over Xet straight from
// a cached tree entry carrying one, bypassing the mirror; the published
// sha256 (lfs.oid) and git oid stay.
func stripXetHash(body []byte, _ *http.Response) ([]byte, map[string]string, error) {
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(body, &entries); err != nil {
		return nil, nil, fmt.Errorf("%w: tree page is not a JSON array", mirror.ErrUpstream)
	}
	for _, e := range entries {
		delete(e, "xetHash")
	}
	out, err := json.Marshal(entries)
	if err != nil {
		return nil, nil, err
	}
	return out, nil, nil
}

// treeEntry is one entry of a tree page.
type treeEntry struct {
	Type string `json:"type"`
	OID  string `json:"oid"`
	Size int64  `json:"size"`
	Path string `json:"path"`
	LFS  *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

// fileInfo is what a file is answered and verified with.
type fileInfo struct {
	etag  string // the published hash: lfs.oid, else the git blob id
	size  int64
	check mirror.Check
}

// errEntryNotFound: the file is not listed in its directory at the commit.
var errEntryNotFound = errors.New("huggingface: entry not found")

// info turns a listed file into its fileInfo; an entry without a usable
// hash is mirror.ErrIntegrityUnknown.
func (e treeEntry) info() (fileInfo, error) {
	if e.LFS != nil {
		if len(e.LFS.OID) != 64 || !isLowerHex(e.LFS.OID) || e.LFS.Size < 0 {
			return fileInfo{}, mirror.ErrIntegrityUnknown
		}
		return fileInfo{etag: e.LFS.OID, size: e.LFS.Size, check: mirror.Check{SHA256: e.LFS.OID}}, nil
	}
	if len(e.OID) != 40 || !isLowerHex(e.OID) || e.Size < 0 {
		return fileInfo{}, mirror.ErrIntegrityUnknown
	}
	return fileInfo{etag: e.OID, size: e.Size, check: mirror.Check{GitBlobSHA1: e.OID, Size: e.Size}}, nil
}

// fileInfo finds filePath in the pages of its parent directory at sha,
// following the stored next links. It is errEntryNotFound only when the
// listing ends: the last page names no next page. A listing that does not
// end -- a next page already followed (a cycle, a page naming itself) or
// more than maxPages pages -- is errBadNextLink (502), never a false
// EntryNotFound, which huggingface_hub would record as a missing file.
func (h *handler) fileInfo(ctx context.Context, kind, repo, sha, filePath string) (fileInfo, error) {
	dir := path.Dir(filePath)
	if dir == "." {
		dir = ""
	}
	q := TreeQuery{}
	seen := map[TreeQuery]bool{}
	for range maxPages {
		seen[q] = true
		pg, err := h.parsedTreePage(ctx, kind, repo, sha, dir, q)
		if err != nil {
			return fileInfo{}, err
		}
		if te, found := pg.files[filePath]; found {
			return te.info()
		}
		next, ok, err := nextTreeQuery(pg.link)
		switch {
		case err != nil:
			return fileInfo{}, err
		case !ok:
			return fileInfo{}, errEntryNotFound
		case seen[next]:
			return fileInfo{}, errBadNextLink
		}
		q = next
	}
	return fileInfo{}, errBadNextLink
}

// parseTreeFiles returns the files of a tree page by path (the first entry
// of a path wins).
func parseTreeFiles(page []byte) (map[string]treeEntry, error) {
	var entries []treeEntry
	if err := json.Unmarshal(page, &entries); err != nil {
		return nil, fmt.Errorf("%w: tree page is not a JSON array", mirror.ErrUpstream)
	}
	files := make(map[string]treeEntry, len(entries))
	for _, te := range entries {
		if _, dup := files[te.Path]; !dup && te.Type == "file" {
			files[te.Path] = te
		}
	}
	return files, nil
}

// parsedTreePage is the tree page of dir at sha as fileInfo reads it: from
// the parsed-page cache while the stored entry is still the one it was
// parsed from (same blob; a cache delete or a replaced page is read again),
// else read through treePage, parsed and cached.
func (h *handler) parsedTreePage(ctx context.Context, kind, repo, sha, dir string, q TreeQuery) (*treePageInfo, error) {
	key := TreeKey(kind, repo, sha, dir, q)
	source := h.env.Source.Name
	if pg := h.pages.get(source, key); pg != nil {
		if e, ok := h.env.Held(key); ok && e.SHA256 == pg.sha {
			return pg, nil
		}
	}
	e, body, err := h.treePage(ctx, kind, repo, sha, dir, q)
	if err != nil {
		return nil, err
	}
	files, err := parseTreeFiles(body)
	if err != nil {
		return nil, err
	}
	h.pages.parsed.Add(1)
	pg := &treePageInfo{sha: e.SHA256, files: files, link: e.Meta[mirror.MetaLink]}
	h.pages.put(source, key, pg)
	return pg, nil
}

// treePage returns the stored (or fetched) tree page of dir at sha. A page
// at a commit never changes.
func (h *handler) treePage(ctx context.Context, kind, repo, sha, dir string, q TreeQuery) (store.Entry, []byte, error) {
	upstream := h.endpoint + "/" + treePath(kind, repo, sha, dir, true) + "?" + q.Encode()
	return h.env.Meta(ctx, TreeKey(kind, repo, sha, dir, q), upstream, nil, immutableTTL, stripXetHash)
}

// escapePath escapes every segment of p.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func isLowerHex(s string) bool {
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
