// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package jsonobj reads and writes the JSON configuration files of client
// applications without disturbing them: objects keep their key order,
// number literals are preserved, and output is byte-identical to the
// reference scripts' json.dumps(..., ensure_ascii=False, indent=2) plus a
// trailing newline. Malformed input (byte order mark, invalid UTF-8,
// comments, trailing data, NaN/Infinity) is rejected instead of repaired.
package jsonobj

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"slices"
	"unicode/utf8"
)

// Error is a user-facing (German) failure.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

// Decoding failures.
//
//nolint:misspell // German text
var (
	ErrInvalid   error = &Error{Msg: "Ungültiges JSON; keine Konfiguration geändert."}
	ErrNotObject error = &Error{Msg: "Eine vorhandene Konfigurationsdatei ist kein JSON-Objekt; nichts geändert."}
)

// Object is a JSON object that remembers the order of its keys. The zero
// value is an empty object ready to use.
type Object struct {
	keys []string
	vals map[string]any
}

// Get returns the value of key and whether it is present.
func (o *Object) Get(key string) (any, bool) {
	v, ok := o.vals[key]
	return v, ok
}

// Set stores v under key: an existing key keeps its position, a new key is
// appended (like assignment to a Python dict).
func (o *Object) Set(key string, v any) {
	if o.vals == nil {
		o.vals = map[string]any{}
	}
	if _, ok := o.vals[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = v
}

// Delete removes key if present.
func (o *Object) Delete(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	o.keys = slices.DeleteFunc(o.keys, func(k string) bool { return k == key })
}

// Keys returns the keys in order.
func (o *Object) Keys() []string { return slices.Clone(o.keys) }

// Len returns the number of keys.
func (o *Object) Len() int { return len(o.keys) }

var utf8BOM = []byte{0xef, 0xbb, 0xbf}

// Decode parses exactly one JSON document. Objects become *Object, arrays
// []any, numbers json.Number; strings, booleans and null map to Go values.
// A duplicate key keeps its first position and its last value.
func Decode(data []byte) (any, error) {
	if bytes.HasPrefix(data, utf8BOM) || !utf8.Valid(data) {
		return nil, ErrInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, ErrInvalid
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, ErrInvalid
	}
	return v, nil
}

// DecodeObject is Decode for documents whose top level must be an object.
func DecodeObject(data []byte) (*Object, error) {
	v, err := Decode(data)
	if err != nil {
		return nil, err
	}
	obj, ok := v.(*Object)
	if !ok {
		return nil, ErrNotObject
	}
	return obj, nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		return decodeObjectBody(dec)
	case '[':
		return decodeArrayBody(dec)
	}
	return nil, ErrInvalid
}

// decodeObjectBody decodes the members after '{' and consumes the '}'.
func decodeObjectBody(dec *json.Decoder) (*Object, error) {
	obj := &Object{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := kt.(string)
		v, err := decodeValue(dec)
		if err != nil {
			return nil, err
		}
		obj.Set(key, v)
	}
	_, err := dec.Token()
	return obj, err
}

// decodeArrayBody decodes the elements after '[' and consumes the ']'.
func decodeArrayBody(dec *json.Decoder) ([]any, error) {
	list := []any{}
	for dec.More() {
		v, err := decodeValue(dec)
		if err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	_, err := dec.Token()
	return list, err
}

// DeepCopy copies a JSON-shaped value (*Object, map[string]any, []any and
// scalars).
func DeepCopy(v any) any {
	switch t := v.(type) {
	case *Object:
		if t == nil {
			return t
		}
		out := &Object{keys: slices.Clone(t.keys), vals: make(map[string]any, len(t.vals))}
		for k, e := range t.vals {
			out.vals[k] = DeepCopy(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[k] = DeepCopy(e)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = DeepCopy(e)
		}
		return out
	}
	return v
}

// Equal reports whether a and b are the same JSON value in the sense of
// Python's ==: key order is ignored and numbers compare by value.
func Equal(a, b any) bool {
	na, errA := normalize(a)
	nb, errB := normalize(b)
	return errA == nil && errB == nil && equal(na, nb)
}

// normalize turns any encodable value into Decode's representation.
func normalize(v any) (any, error) {
	raw, err := Encode(v)
	if err != nil {
		return nil, err
	}
	return Decode(raw)
}

func equal(a, b any) bool {
	switch x := a.(type) {
	case *Object:
		y, ok := b.(*Object)
		return ok && equalObjects(x, y)
	case []any:
		y, ok := b.([]any)
		return ok && equalLists(x, y)
	case json.Number:
		y, ok := b.(json.Number)
		return ok && equalNumbers(x, y)
	}
	return a == b
}

func equalObjects(x, y *Object) bool {
	if x.Len() != y.Len() {
		return false
	}
	for _, k := range x.keys {
		w, ok := y.vals[k]
		if !ok || !equal(x.vals[k], w) {
			return false
		}
	}
	return true
}

func equalLists(x, y []any) bool {
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if !equal(x[i], y[i]) {
			return false
		}
	}
	return true
}

// equalNumbers compares by exact rational value, falling back to the
// literal text.
func equalNumbers(x, y json.Number) bool {
	rx, okX := new(big.Rat).SetString(x.String())
	ry, okY := new(big.Rat).SetString(y.String())
	if okX && okY {
		return rx.Cmp(ry) == 0
	}
	return x == y
}
