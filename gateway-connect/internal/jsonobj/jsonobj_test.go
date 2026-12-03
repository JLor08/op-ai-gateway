// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package jsonobj

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
)

func mustDecode(t *testing.T, doc string) any {
	t.Helper()
	v, err := Decode([]byte(doc))
	if err != nil {
		t.Fatalf("decode %q: %v", doc, err)
	}
	return v
}

func mustEncode(t *testing.T, v any) string {
	t.Helper()
	out, err := Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// Expected outputs below were produced by Python's
// json.dumps(v, ensure_ascii=False, indent=2, allow_nan=False) + "\n".

func TestOutOfOrderKeysRoundTripExactlyAsPython(t *testing.T) {
	v := mustDecode(t, `{"z":1,"a":{"y":2,"b":3},"e":[],"o":{},"l":[1,{"k":null}],"t":true}`)
	want := "{\n  \"z\": 1,\n  \"a\": {\n    \"y\": 2,\n    \"b\": 3\n  },\n  \"e\": [],\n  \"o\": {},\n" +
		"  \"l\": [\n    1,\n    {\n      \"k\": null\n    }\n  ],\n  \"t\": true\n}\n"
	if got := mustEncode(t, v); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	// The formatted output is a fixed point.
	if got := mustEncode(t, mustDecode(t, want)); got != want {
		t.Fatalf("not idempotent: %q", got)
	}
}

func TestSetKeepsPositionOfExistingKeyAndAppendsNewKey(t *testing.T) {
	obj, err := DecodeObject([]byte(`{"z":1,"a":2}`))
	if err != nil {
		t.Fatal(err)
	}
	obj.Set("z", "changed")
	obj.Set("m", true)
	if !reflect.DeepEqual(obj.Keys(), []string{"z", "a", "m"}) || obj.Len() != 3 {
		t.Fatalf("keys %v", obj.Keys())
	}
	if v, ok := obj.Get("z"); !ok || v != "changed" {
		t.Fatalf("z = %v", v)
	}
	obj.Delete("a")
	obj.Delete("missing")
	if !reflect.DeepEqual(obj.Keys(), []string{"z", "m"}) {
		t.Fatalf("keys after delete %v", obj.Keys())
	}
	if _, ok := obj.Get("a"); ok {
		t.Fatal("deleted key still present")
	}
	obj.Set("a", 1)
	if got := mustEncode(t, obj); got != "{\n  \"z\": \"changed\",\n  \"m\": true,\n  \"a\": 1\n}\n" {
		t.Fatalf("got %q", got)
	}
	var zero Object
	zero.Set("k", nil)
	if got := mustEncode(t, &zero); got != "{\n  \"k\": null\n}\n" {
		t.Fatalf("zero value: %q", got)
	}
}

func TestDuplicateKeyKeepsFirstPositionAndLastValue(t *testing.T) {
	obj, err := DecodeObject([]byte(`{"a":1,"b":2,"a":3}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustEncode(t, obj); got != "{\n  \"a\": 3,\n  \"b\": 2\n}\n" {
		t.Fatalf("got %q", got)
	}
}

func TestUnicodeIsWrittenRawAndControlsEscapedAsPython(t *testing.T) {
	v := map[string]any{"s": "ä\u2028\"\\\b\f\n\r\t\x01\x1f\x7f/<&>€😀"}
	want := "{\n  \"s\": \"ä\u2028\\\"\\\\\\b\\f\\n\\r\\t\\u0001\\u001f\x7f/<&>€😀\"\n}\n"
	if got := mustEncode(t, v); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

func TestNumberLiteralsArePreserved(t *testing.T) {
	v := mustDecode(t, `{"f":1.50,"big":12345678901234567890,"e":1E400,"n":-0}`)
	want := "{\n  \"f\": 1.50,\n  \"big\": 12345678901234567890,\n  \"e\": 1E400,\n  \"n\": -0\n}\n"
	if got := mustEncode(t, v); got != want {
		t.Fatalf("got %q", got)
	}
}

func TestGoNumbersFormatLikePython(t *testing.T) {
	v := []any{0.1, 100.0, 1e16, 1e-05, 0.0001, math.Copysign(0, -1), 123456789.0, 1.5e300, 7, int64(-3)}
	want := "[\n  0.1,\n  100.0,\n  1e+16,\n  1e-05,\n  0.0001,\n  -0.0,\n  123456789.0,\n  1.5e+300,\n  7,\n  -3\n]\n"
	if got := mustEncode(t, v); got != want {
		t.Fatalf("got %q", got)
	}
}

func TestGoMapsAreSortedAndNestedTypesEncode(t *testing.T) {
	v := map[string]any{
		"b": []map[string]any{{"y": 1, "x": nil}},
		"a": &Object{},
		"c": map[string]bool{"z": true, "k": false},
	}
	want := "{\n  \"a\": {},\n  \"b\": [\n    {\n      \"x\": null,\n      \"y\": 1\n    }\n  ],\n" +
		"  \"c\": {\n    \"k\": false,\n    \"z\": true\n  }\n}\n"
	if got := mustEncode(t, v); got != want {
		t.Fatalf("got %q", got)
	}
}

func TestEncodeRejectsNonFiniteAndUnsupported(t *testing.T) {
	for _, v := range []any{1.0 / zero(), json.Number("NaN"), json.Number(`"x"`), make(chan int), map[int]any{1: 1}} {
		if _, err := Encode(v); err == nil {
			t.Fatalf("encoded %v", v)
		}
	}
}

func zero() float64 { return 0 }

func TestDecodeRejectsMalformedInput(t *testing.T) {
	for _, raw := range []string{
		"\xef\xbb\xbf{}", "{} trailing", "{} {}", "{\"a\":\"\xff\"}", `{"a": NaN}`, `{"a": Infinity}`,
		`{"a": -Infinity}`, "", "   ", "// c\n{}", "/* c */{}", `{"a":1,}`, `[1,]`, `{'a':1}`, `{"a" 1}`,
	} {
		if _, err := Decode([]byte(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q: err %v", raw, err)
		}
	}
	for _, raw := range []string{`[1]`, `"s"`, `1`, `null`} {
		if _, err := DecodeObject([]byte(raw)); !errors.Is(err, ErrNotObject) {
			t.Fatalf("%q: err %v", raw, err)
		}
	}
}

func TestDecodeTypes(t *testing.T) {
	v := mustDecode(t, ` {"o":{"k":[1,"s",true,null]}} `)
	obj := v.(*Object)
	inner, _ := obj.Get("o")
	list, _ := inner.(*Object).Get("k")
	if !reflect.DeepEqual(list, []any{json.Number("1"), "s", true, nil}) {
		t.Fatalf("list %#v", list)
	}
}

func TestDeepCopyIsIndependent(t *testing.T) {
	src := mustDecode(t, `{"a":{"b":[1,{"c":2}]},"m":1}`).(*Object)
	cp := DeepCopy(src).(*Object)
	inner, _ := cp.Get("a")
	inner.(*Object).Set("new", 1)
	cp.Set("m", 2)
	if got := mustEncode(t, src); got != mustEncode(t, mustDecode(t, `{"a":{"b":[1,{"c":2}]},"m":1}`)) {
		t.Fatalf("source changed: %s", got)
	}
	m := DeepCopy(map[string]any{"l": []any{map[string]any{"x": 1}}}).(map[string]any)
	m["l"].([]any)[0].(map[string]any)["x"] = 2
	if DeepCopy((*Object)(nil)) != (*Object)(nil) {
		t.Fatal("nil object")
	}
}

func TestEqualIgnoresKeyOrderAndComparesNumbersByValue(t *testing.T) {
	a := mustDecode(t, `{"z":1.50,"a":{"y":[1,2],"b":null}}`)
	b := map[string]any{"a": map[string]any{"b": nil, "y": []int{1, 2}}, "z": 1.5}
	if !Equal(a, b) {
		t.Fatal("equal values reported different")
	}
	for _, c := range []any{
		map[string]any{"a": map[string]any{"b": nil, "y": []int{2, 1}}, "z": 1.5},
		map[string]any{"a": map[string]any{"b": nil, "y": []int{1, 2}}, "z": 1.5, "x": 0},
		map[string]any{"a": map[string]any{"b": false, "y": []int{1, 2}}, "z": 1.5},
		map[string]any{"a": map[string]any{"b": nil, "y": []int{1, 2}}, "z": "1.5"},
	} {
		if Equal(a, c) {
			t.Fatalf("different values reported equal: %v", c)
		}
	}
}
