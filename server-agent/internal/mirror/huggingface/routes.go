// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package huggingface

import (
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// routeKind is what a request path names.
type routeKind int

const (
	routeInfo    routeKind = iota + 1 // api/<kind>/<repo>[/revision/<rev>]
	routeTree                         // api/<kind>/<repo>/tree/<rev>[/<dir>]
	routeResolve                      // [datasets/]<repo>/resolve/<rev>/<path>
)

// route is a parsed request path; every part is decoded.
type route struct {
	what routeKind
	kind string // KindModels or KindDatasets
	repo string
	rev  string // "" for the info route without a revision
	rest string // the tree's directory or the resolved file's path
}

var (
	repoRe     = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,95}/)?[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	revisionRe = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,128}$`)
	expandRe   = regexp.MustCompile(`^[A-Za-z]{1,64}$`)
)

// maxExpand bounds the expand values of an info request.
const maxExpand = 32

// ValidRepo reports whether repo is a repository id: an optional
// "<namespace>/" and a name, each 1..96 bytes starting alphanumeric.
func ValidRepo(repo string) bool { return repoRe.MatchString(repo) }

// ValidRevision reports whether rev is a usable revision: 1..128 bytes of
// [A-Za-z0-9._/-] without "..".
func ValidRevision(rev string) bool {
	return revisionRe.MatchString(rev) && !strings.Contains(rev, "..")
}

// parseRoute parses an escaped request path (without its leading slash).
// It splits on the escaped path, so a quoted revision (refs%2Fpr%2F1) is
// one segment, then decodes each segment.
func parseRoute(escaped string) (route, bool) {
	segs := strings.Split(escaped, "/")
	for i, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil {
			return route{}, false
		}
		segs[i] = d
	}
	switch segs[0] {
	case "api":
		if len(segs) < 2 || (segs[1] != KindModels && segs[1] != KindDatasets) {
			return route{}, false
		}
		return parseRepo(segs[1], segs[2:], apiRest)
	case KindDatasets:
		return parseRepo(KindDatasets, segs[1:], resolveRest)
	case "spaces":
		return route{}, false
	}
	return parseRepo(KindModels, segs, resolveRest)
}

// parseRepo takes the repo from the front of segs, a namespaced one
// ("<ns>/<name>") first, and lets rest parse what follows.
func parseRepo(kind string, segs []string, rest func(rt *route, segs []string) bool) (route, bool) {
	for _, n := range []int{2, 1} {
		if len(segs) < n || slices.ContainsFunc(segs[:n], func(s string) bool { return strings.Contains(s, "/") }) {
			continue
		}
		rt := route{kind: kind, repo: strings.Join(segs[:n], "/")}
		if ValidRepo(rt.repo) && rest(&rt, segs[n:]) {
			return rt, true
		}
	}
	return route{}, false
}

// apiRest parses what follows the repo of an api path: nothing,
// revision/<rev> or tree/<rev>[/<dir>].
func apiRest(rt *route, segs []string) bool {
	switch {
	case len(segs) == 0:
		rt.what = routeInfo
		return true
	case segs[0] == "revision" && len(segs) == 2 && ValidRevision(segs[1]):
		rt.what, rt.rev = routeInfo, segs[1]
		return true
	case segs[0] == "tree" && len(segs) >= 2 && ValidRevision(segs[1]):
		rt.what, rt.rev, rt.rest = routeTree, segs[1], strings.Join(segs[2:], "/")
		return rt.rest == "" || cleanPath(rt.rest)
	}
	return false
}

// resolveRest parses what follows the repo of a file path:
// resolve/<rev>/<path>.
func resolveRest(rt *route, segs []string) bool {
	if len(segs) < 3 || segs[0] != "resolve" || !ValidRevision(segs[1]) {
		return false
	}
	rt.what, rt.rev, rt.rest = routeResolve, segs[1], strings.Join(segs[2:], "/")
	return cleanPath(rt.rest)
}

// cleanPath reports whether p is a relative path without empty, "." or ".."
// segments.
func cleanPath(p string) bool {
	if p == "" {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// infoQuery is the canonical query of an info request: blobs and
// securityStatus as booleans, expand values (at most 32, letters only)
// sorted without duplicates; any other parameter dropped. A malformed value
// is refused.
func infoQuery(q url.Values) (string, bool) {
	out := url.Values{}
	for _, name := range []string{"blobs", "securityStatus"} {
		if _, present := q[name]; !present {
			continue
		}
		b, ok := boolParam(q, name)
		if !ok {
			return "", false
		}
		out.Set(name, strconv.FormatBool(b))
	}
	expand := q["expand"]
	if len(expand) > maxExpand {
		return "", false
	}
	for _, v := range expand {
		if !expandRe.MatchString(v) {
			return "", false
		}
	}
	if len(expand) > 0 {
		out["expand"] = slices.Compact(slices.Sorted(slices.Values(expand)))
	}
	return out.Encode(), true
}

// isSHA reports whether rev is a commit id (40 lower-case hex digits).
func isSHA(rev string) bool { return len(rev) == 40 && isLowerHex(rev) }
