// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pypi

import (
	"bytes"
	"encoding/json"
	"errors"
	"html"
	"mime"
	"net/url"
	"strings"
)

// filesPrefix starts every rewritten file link. A project page is served at
// <mount>/simple/<project>/, so the link resolves to
// <mount>/files/<project>/<host>/<path> under any mount.
const filesPrefix = "../../files/"

// rewritePage rewrites every file URL of a project page (PEP 691 JSON or PEP
// 503 HTML, chosen by ctype) to filesPrefix + <project>/<host>/<path>, keeping
// the fragment and every other attribute or field. URLs are first resolved
// against page. A file URL that is not https or whose host allowed refuses is
// dropped; dropped counts those per host.
func rewritePage(body []byte, ctype, project string, page *url.URL, allowed func(host string) bool) ([]byte, map[string]int, error) {
	dropped := map[string]int{}
	rw := func(href string) (string, bool) {
		out, host, ok := rewriteLink(href, project, page, allowed)
		if !ok {
			dropped[host]++
		}
		return out, ok
	}
	if isJSON(ctype) {
		out, err := rewriteJSON(body, rw)
		return out, dropped, err
	}
	return rewriteHTML(body, rw), dropped, nil
}

// rewriteLink returns the mirror link for href, or ok false (with the host,
// for logging) when href is refused.
func rewriteLink(href, project string, page *url.URL, allowed func(string) bool) (out, host string, ok bool) {
	ref, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return "", "", false
	}
	u := page.ResolveReference(ref)
	host = normalizeHost(u.Host)
	p := u.EscapedPath()
	if u.Scheme != "https" || host == "" || !allowed(host) || len(p) < 2 {
		return "", host, false
	}
	out = filesPrefix + project + "/" + host + p
	if u.Fragment != "" {
		out += "#" + u.EscapedFragment()
	}
	return out, host, true
}

// normalizeHost lower-cases a host and drops a default :443 port, as the
// fetcher's allowlist does.
func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(h), ":443")
}

// isJSON reports whether a project page's content type is the PEP 691 JSON
// form; anything else is read as HTML.
func isJSON(ctype string) bool {
	mt, _, err := mime.ParseMediaType(ctype)
	if err != nil {
		return false
	}
	return mt == "application/json" || strings.HasSuffix(mt, "+json")
}

// rewriteJSON rewrites the url of every entry of "files", dropping the
// entries rw refuses; every other field is kept as published.
func rewriteJSON(body []byte, rw func(string) (string, bool)) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, errors.New("pypi: project page is not valid JSON")
	}
	raw, ok := doc["files"]
	if !ok {
		return body, nil
	}
	var files []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &files); err != nil {
		return nil, errors.New("pypi: project page files are not a list of objects")
	}
	kept := make([]map[string]json.RawMessage, 0, len(files))
	for _, f := range files {
		var u string
		if json.Unmarshal(f["url"], &u) != nil {
			continue // no usable URL: nothing a client could fetch
		}
		out, ok := rw(u)
		if !ok {
			continue
		}
		enc, err := marshal(out)
		if err != nil {
			return nil, err
		}
		f["url"] = enc
		kept = append(kept, f)
	}
	enc, err := marshal(kept)
	if err != nil {
		return nil, err
	}
	doc["files"] = enc
	return marshal(doc)
}

// marshal encodes v without HTML escaping.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// rewriteHTML replaces the href value of every <a> tag with rw's result and
// removes the element when rw refuses it: through its </a>, or only the start
// tag when another <a> (or the end of the page) comes first. The rest of the
// page is copied byte for byte.
func rewriteHTML(page []byte, rw func(string) (string, bool)) []byte {
	var out bytes.Buffer
	out.Grow(len(page))
	last := 0
	scanAnchors(page, func(a anchor) {
		// last never passes a later start tag (elementEnd stops before one),
		// but never slice backwards whatever the page holds.
		if a.hrefStart < 0 || a.start < last {
			return
		}
		newHref, ok := rw(a.attrs["href"])
		if !ok {
			out.Write(page[last:a.start])
			last = elementEnd(page, a.end)
			return
		}
		out.Write(page[last:a.hrefStart])
		out.WriteString(html.EscapeString(newHref))
		last = a.hrefEnd
	})
	out.Write(page[last:])
	return out.Bytes()
}

// anchor is one <a> start tag of an HTML page.
type anchor struct {
	start, end         int // the tag: page[start:end], from '<' through '>'
	hrefStart, hrefEnd int // the raw href value (inside any quotes); -1 without href
	// attrs holds the unescaped attribute values by lower-cased name.
	attrs map[string]string
}

// scanAnchors calls fn for every <a> start tag of page in order, skipping
// comments. It is a minimal tokenizer for simple-index pages, not a general
// HTML parser.
func scanAnchors(page []byte, fn func(anchor)) {
	for i := 0; i < len(page); {
		j := bytes.IndexByte(page[i:], '<')
		if j < 0 {
			return
		}
		j += i
		if bytes.HasPrefix(page[j:], []byte("<!--")) {
			k := bytes.Index(page[j+4:], []byte("-->"))
			if k < 0 {
				return
			}
			i = j + 4 + k + 3
			continue
		}
		if j+2 < len(page) && isAnchorTag(page, j+1) {
			a, ok := parseAnchor(page, j)
			if !ok {
				return // unterminated tag
			}
			fn(a)
			i = a.end
			continue
		}
		i = j + 1
	}
}

func isTagNameEnd(c byte) bool { return isSpace(c) || c == '>' || c == '/' }

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

// parseAnchor reads the attributes of the <a tag at start.
func parseAnchor(page []byte, start int) (anchor, bool) {
	a := anchor{start: start, hrefStart: -1, hrefEnd: -1, attrs: map[string]string{}}
	k := start + 2
	for k < len(page) {
		c := page[k]
		if isSpace(c) || c == '/' {
			k++
			continue
		}
		if c == '>' {
			a.end = k + 1
			return a, true
		}
		var name string
		name, k = scanAttrName(page, k)
		k = skipSpaces(page, k)
		if k >= len(page) || page[k] != '=' {
			a.setAttr(name, "", -1, -1) // no value
			continue
		}
		k = skipSpaces(page, k+1) // past the '='
		if k >= len(page) {
			break
		}
		var vs, ve int
		var ok bool
		if vs, ve, k, ok = scanAttrValue(page, k); !ok {
			return anchor{}, false
		}
		a.setAttr(name, html.UnescapeString(string(page[vs:ve])), vs, ve)
	}
	return anchor{}, false
}

// setAttr records the attribute name with its unescaped value; vs and ve
// bound the raw value in the page (-1 without one). The first of duplicate
// attributes wins, as in HTML.
func (a *anchor) setAttr(name, value string, vs, ve int) {
	if _, dup := a.attrs[name]; dup {
		return
	}
	a.attrs[name] = value
	if name == "href" {
		a.hrefStart, a.hrefEnd = vs, ve
	}
}

// skipSpaces returns the offset of the first non-space byte at or after k.
func skipSpaces(page []byte, k int) int {
	for k < len(page) && isSpace(page[k]) {
		k++
	}
	return k
}

// scanAttrName reads the lower-cased attribute name at k and returns it with
// the offset after it.
func scanAttrName(page []byte, k int) (string, int) {
	nameStart := k
	for k < len(page) && !isSpace(page[k]) && page[k] != '=' && page[k] != '>' && page[k] != '/' {
		k++
	}
	return strings.ToLower(string(page[nameStart:k])), k
}

// scanAttrValue reads the attribute value at k, quoted or bare. It returns
// the raw value's bounds (inside any quotes) and the offset after it; ok is
// false for a quote that is never closed.
func scanAttrValue(page []byte, k int) (vs, ve, next int, ok bool) {
	if q := page[k]; q == '"' || q == '\'' {
		end := bytes.IndexByte(page[k+1:], q)
		if end < 0 {
			return 0, 0, k, false
		}
		return k + 1, k + 1 + end, k + 1 + end + 1, true
	}
	vs = k
	for k < len(page) && !isSpace(page[k]) && page[k] != '>' {
		k++
	}
	return vs, k, k, true
}

// elementEnd returns the offset after the </a> closing the element whose
// start tag ends at from. When another <a> start tag comes first, or there is
// no </a>, the element is unclosed and elementEnd returns from, so removing
// it removes only its start tag and never a later anchor.
func elementEnd(page []byte, from int) int {
	for i := from; i < len(page); {
		j := bytes.IndexByte(page[i:], '<')
		if j < 0 {
			return from
		}
		j += i
		switch {
		case isAnchorTag(page, j+1):
			return from
		case j+1 < len(page) && page[j+1] == '/' && isAnchorTag(page, j+2):
			k := bytes.IndexByte(page[j:], '>')
			if k < 0 {
				return from
			}
			return j + k + 1
		}
		i = j + 1
	}
	return from
}

// isAnchorTag reports whether page[at:] starts with the tag name "a" (either
// case) followed by the end of the name or of the page.
func isAnchorTag(page []byte, at int) bool {
	if at >= len(page) || (page[at] != 'a' && page[at] != 'A') {
		return false
	}
	return at+1 == len(page) || isTagNameEnd(page[at+1])
}

// pageLink is one file link of a stored (rewritten) project page with the
// hashes published for it ("" = none).
type pageLink struct {
	href       string // as stored, fragment included
	sha256     string // of the file
	metaSHA256 string // of its core metadata file (PEP 658/714)
}

// FileLinks lists the file links of a project page as the adapter serves it
// (PEP 691 JSON or PEP 503 HTML, chosen by ctype), as written on the page:
// page-relative, fragments included. The prefill runner reads the pages of
// the internal endpoint with it.
func FileLinks(body []byte, ctype string) []string {
	links := pageLinks(body, ctype)
	out := make([]string, len(links))
	for i, l := range links {
		out[i] = l.href
	}
	return out
}

// pageLinks lists the file links of a stored project page. A file's sha256
// is taken from the JSON hashes, else from the #sha256= fragment; the
// metadata hash from core-metadata (or the older dist-info-metadata).
func pageLinks(body []byte, ctype string) []pageLink {
	if !isJSON(ctype) {
		var links []pageLink
		scanAnchors(body, func(a anchor) {
			if a.hrefStart < 0 {
				return
			}
			meta, ok := a.attrs["data-core-metadata"]
			if !ok {
				meta = a.attrs["data-dist-info-metadata"]
			}
			links = append(links, pageLink{href: a.attrs["href"], sha256: fragmentSHA256(a.attrs["href"]), metaSHA256: hashParam(meta)})
		})
		return links
	}
	var doc struct {
		Files []struct {
			URL          string            `json:"url"`
			Hashes       map[string]string `json:"hashes"`
			CoreMetadata json.RawMessage   `json:"core-metadata"`
			DistInfo     json.RawMessage   `json:"dist-info-metadata"`
		} `json:"files"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	links := make([]pageLink, 0, len(doc.Files))
	for _, f := range doc.Files {
		l := pageLink{href: f.URL, sha256: validSHA256(f.Hashes["sha256"])}
		if l.sha256 == "" {
			l.sha256 = fragmentSHA256(f.URL)
		}
		meta := f.CoreMetadata
		if len(meta) == 0 {
			meta = f.DistInfo
		}
		var mh map[string]string
		if json.Unmarshal(meta, &mh) == nil {
			l.metaSHA256 = validSHA256(mh["sha256"])
		}
		links = append(links, l)
	}
	return links
}

// fragmentSHA256 returns the sha256 of a link's #sha256=<hex> fragment.
func fragmentSHA256(href string) string {
	_, frag, ok := strings.Cut(href, "#")
	if !ok {
		return ""
	}
	return hashParam(frag)
}

// hashParam returns the hex of a "sha256=<hex>" value (& separated parts
// allowed), "" when there is none.
func hashParam(v string) string {
	for part := range strings.SplitSeq(v, "&") {
		if h, ok := strings.CutPrefix(part, "sha256="); ok {
			return validSHA256(h)
		}
	}
	return ""
}

// validSHA256 returns h lower-cased when it is a SHA-256 hex digest, else "".
func validSHA256(h string) string {
	h = strings.ToLower(h)
	if len(h) != 64 {
		return ""
	}
	for i := 0; i < len(h); i++ {
		if c := h[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return h
}
