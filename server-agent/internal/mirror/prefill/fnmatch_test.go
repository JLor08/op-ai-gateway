// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import "testing"

// TestFnmatch pins the pattern rules huggingface_hub's filter_repo_objects
// applies with Python's fnmatch: "*" crosses "/", "?" is one character,
// classes and negated classes, and a trailing "/" matches everything below.
func TestFnmatch(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"*.safetensors", "model-00001-of-00002.safetensors", true},
		{"*.json", "sub/config.json", true},
		{"onnx/", "onnx/model.onnx", true},
		{"model-?.bin", "model-1.bin", true},
		{"[!a]*", "abc", false},
		{"*.bin", "model.binx", false},
		{"[!a]*", "bcd", true},
		{"model-[0-9].bin", "model-7.bin", true},
		{"model-[0-9].bin", "model-x.bin", false},
		{"model-?.bin", "model-10.bin", false},
		{"onnx/", "onnx", false},
		{"*", "a/b/c", true},
		{"config.json", "config.json", true},
		{"config.json", "configXjson", false},
		{"[*].txt", "*.txt", true},
		{"[*].txt", "a.txt", false},
		{"[", "[", true},       // an unclosed class is a literal "["
		{"a[]b", "a[]b", true}, // so is "[]" without a closing bracket after it
		{"[]]x", "]x", true},   // a leading "]" is part of the class
		{"[a-]", "-", true},
		{"[z-a]", "m", false}, // an empty range matches nothing
		{"", "", true},
		{"", "a", false},
	}
	for _, c := range cases {
		if got := fnmatch(c.pattern, c.name); got != c.want {
			t.Errorf("fnmatch(%q, %q) = %v, want %v", c.pattern, c.name, got, c.want)
		}
	}
}
