// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import "strings"

// fnmatch reports whether name matches pattern the way huggingface_hub's
// filter_repo_objects matches repo paths: Python's fnmatch.fnmatch (on a
// POSIX system) after a pattern ending in "/" got "*" appended. "*" matches
// any run of characters, "/" included; "?" one character; "[...]" one
// character of the class and "[!...]" one character outside it, where a
// first "]" belongs to the class, "a-z" is a range (an inverted range
// matches nothing) and a "[" without a closing "]" is a literal. Nothing is
// escaped: a backslash is an ordinary character.
func fnmatch(pattern, name string) bool {
	if strings.HasSuffix(pattern, "/") {
		pattern += "*"
	}
	return matchTokens(compilePattern(pattern), []rune(name))
}

// patToken is one element of a compiled pattern.
type patToken struct {
	kind   byte // '*', '?', '[' or 'l' (literal)
	lit    rune
	neg    bool
	ranges [][2]rune // the class's ranges; a single character is a range of one
}

// compilePattern splits pattern into tokens, as Python's fnmatch.translate
// reads it.
func compilePattern(pattern string) []patToken {
	p := []rune(pattern)
	var out []patToken
	for i := 0; i < len(p); {
		switch p[i] {
		case '*':
			if len(out) == 0 || out[len(out)-1].kind != '*' {
				out = append(out, patToken{kind: '*'})
			}
			i++
		case '?':
			out = append(out, patToken{kind: '?'})
			i++
		case '[':
			tok, next, ok := parseClass(p, i+1)
			if !ok {
				out = append(out, patToken{kind: 'l', lit: '['})
				i++
				continue
			}
			out = append(out, tok)
			i = next
		default:
			out = append(out, patToken{kind: 'l', lit: p[i]})
			i++
		}
	}
	return out
}

// parseClass reads a class whose content starts at p[i] (just after "[").
// It returns the class token and the index after its "]"; ok is false when
// the class is not closed.
func parseClass(p []rune, i int) (tok patToken, next int, ok bool) {
	j := i
	if j < len(p) && p[j] == '!' {
		j++
	}
	if j < len(p) && p[j] == ']' {
		j++
	}
	for j < len(p) && p[j] != ']' {
		j++
	}
	if j >= len(p) {
		return patToken{}, 0, false
	}
	content := p[i:j]
	tok = patToken{kind: '['}
	if len(content) > 0 && content[0] == '!' {
		tok.neg, content = true, content[1:]
	}
	for k := 0; k < len(content); {
		if k+2 < len(content) && content[k+1] == '-' {
			tok.ranges = append(tok.ranges, [2]rune{content[k], content[k+2]})
			k += 3
			continue
		}
		tok.ranges = append(tok.ranges, [2]rune{content[k], content[k]})
		k++
	}
	return tok, j + 1, true
}

// matches reports whether the one-character token t matches c.
func (t patToken) matches(c rune) bool {
	switch t.kind {
	case '?':
		return true
	case 'l':
		return t.lit == c
	}
	in := false
	for _, r := range t.ranges {
		if r[0] <= c && c <= r[1] {
			in = true
			break
		}
	}
	return in != t.neg
}

// matchTokens matches name against the whole token list: the classic
// wildcard walk that backtracks to the last "*" only, linear in practice.
func matchTokens(toks []patToken, name []rune) bool {
	ti, ni := 0, 0
	star, mark := -1, 0 // the last "*" token and the name index it resumes at
	for ni < len(name) {
		switch {
		case ti < len(toks) && toks[ti].kind == '*':
			star, mark = ti, ni
			ti++
		case ti < len(toks) && toks[ti].matches(name[ni]):
			ti++
			ni++
		case star >= 0:
			mark++
			ti, ni = star+1, mark
		default:
			return false
		}
	}
	for ti < len(toks) && toks[ti].kind == '*' {
		ti++
	}
	return ti == len(toks)
}
