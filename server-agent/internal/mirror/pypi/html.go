// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package pypi

import (
	"bytes"
	"encoding/json"
	"errors"
	"html"
	"mime"
	"strconv"
	"strings"
)

// The PEP 691 JSON media types: v1 and its alias latest.
const (
	jsonV1Type     = "application/vnd.pypi.simple.v1+json"
	jsonLatestType = "application/vnd.pypi.simple.latest+json"
	htmlPageType   = "text/html; charset=utf-8"
)

// acceptsJSON reports whether an Accept header admits the PEP 691 JSON form
// (v1, or latest) with a q above zero. pip before 22.2 asks for text/html
// only and skips any other content type, so a client that does not name the
// JSON type gets the PEP 503 HTML form, whatever else it accepts.
func acceptsJSON(accept string) bool {
	for part := range strings.SplitSeq(accept, ",") {
		mt, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil || (mt != jsonV1Type && mt != jsonLatestType) {
			continue
		}
		q, err := strconv.ParseFloat(params["q"], 64)
		if params["q"] == "" || (err == nil && q > 0) {
			return true
		}
	}
	return false
}

// jsonFile is the part of a PEP 691 file entry the HTML form carries.
type jsonFile struct {
	Filename       string            `json:"filename"`
	URL            string            `json:"url"`
	Hashes         map[string]string `json:"hashes"`
	RequiresPython *string           `json:"requires-python"`
	Yanked         json.RawMessage   `json:"yanked"`
	CoreMetadata   json.RawMessage   `json:"core-metadata"`
	DistInfoMeta   json.RawMessage   `json:"dist-info-metadata"`
	DistInfoLegacy json.RawMessage   `json:"data-dist-info-metadata"`
}

// renderHTML renders a stored PEP 691 project page (its file URLs already
// rewritten to the mirror) as the PEP 503 HTML form: one anchor per file,
// the href the stored URL with a #sha256= fragment when the page publishes
// that hash, and data-requires-python, data-yanked and
// data-dist-info-metadata / data-core-metadata (PEP 714 names both) where
// the JSON has them. Every value is HTML-escaped.
func renderHTML(body []byte, project string) ([]byte, error) {
	var doc struct {
		Name  string     `json:"name"`
		Files []jsonFile `json:"files"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, errors.New("pypi: stored project page is not valid JSON")
	}
	name := doc.Name
	if name == "" {
		name = project
	}
	var b bytes.Buffer
	title := html.EscapeString("Links for " + name)
	b.WriteString("<!DOCTYPE html>\n<html>\n<head>\n<meta name=\"pypi:repository-version\" content=\"1.0\">\n<title>")
	b.WriteString(title)
	b.WriteString("</title>\n</head>\n<body>\n<h1>")
	b.WriteString(title)
	b.WriteString("</h1>\n")
	for _, f := range doc.Files {
		if f.URL == "" {
			continue
		}
		b.WriteString(`<a href="`)
		b.WriteString(html.EscapeString(fileHref(f)))
		b.WriteByte('"')
		if f.RequiresPython != nil && *f.RequiresPython != "" {
			attr(&b, "data-requires-python", *f.RequiresPython)
		}
		if v, ok := yankedValue(f.Yanked); ok {
			attr(&b, "data-yanked", v)
		}
		if v, ok := metadataValue(f.CoreMetadata, f.DistInfoMeta, f.DistInfoLegacy); ok {
			attr(&b, "data-dist-info-metadata", v)
			attr(&b, "data-core-metadata", v)
		}
		b.WriteByte('>')
		label := f.Filename
		if label == "" {
			label = f.URL[strings.LastIndex(f.URL, "/")+1:]
		}
		b.WriteString(html.EscapeString(label))
		b.WriteString("</a><br/>\n")
	}
	b.WriteString("</body>\n</html>\n")
	return b.Bytes(), nil
}

func attr(b *bytes.Buffer, name, value string) {
	b.WriteByte(' ')
	b.WriteString(name)
	b.WriteString(`="`)
	b.WriteString(html.EscapeString(value))
	b.WriteByte('"')
}

// fileHref is the stored URL with the page's sha256 as its fragment (PEP 503
// clients read the hash from it); without a published sha256 the URL keeps
// its own fragment.
func fileHref(f jsonFile) string {
	sum := validSHA256(f.Hashes["sha256"])
	if sum == "" {
		return f.URL
	}
	u, _, _ := strings.Cut(f.URL, "#")
	return u + "#sha256=" + sum
}

// yankedValue maps PEP 691's yanked (false, true or a reason) to PEP 592's
// data-yanked: absent, empty or the reason.
func yankedValue(raw json.RawMessage) (string, bool) {
	if absentJSON(raw) {
		return "", false
	}
	var reason string
	if json.Unmarshal(raw, &reason) == nil {
		return reason, true
	}
	var yanked bool
	if json.Unmarshal(raw, &yanked) == nil && yanked {
		return "", true
	}
	return "", false
}

// absentJSON reports whether a field is missing or JSON null: PEP 691 does
// not allow null for yanked or the metadata keys, so a null from a lax index
// reads as the field's absence.
func absentJSON(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// metadataValue maps the first present of PEP 691's core-metadata (or its
// older dist-info-metadata names), true or a hash map, to PEP 658's
// attribute value: "true", or "sha256=<hash>".
func metadataValue(raws ...json.RawMessage) (string, bool) {
	for _, raw := range raws {
		if absentJSON(raw) {
			continue
		}
		var hashes map[string]string
		if json.Unmarshal(raw, &hashes) == nil && hashes != nil {
			if sum := validSHA256(hashes["sha256"]); sum != "" {
				return "sha256=" + sum, true
			}
			return "true", true
		}
		var present bool
		if json.Unmarshal(raw, &present) == nil {
			return "true", present
		}
	}
	return "", false
}
