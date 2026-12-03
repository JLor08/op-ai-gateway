// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package jsonobj

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Encode formats v exactly like Python's json.dumps(v, ensure_ascii=False,
// indent=2, allow_nan=False) followed by a newline. *Object keeps its key
// order; Go maps (values built fresh in Go) are written with sorted keys.
func Encode(v any) ([]byte, error) {
	var b bytes.Buffer
	if err := encode(&b, v, 0); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

var errUnsupported = errors.New("jsonobj: value cannot be encoded as JSON")

func newline(b *bytes.Buffer, level int) {
	b.WriteByte('\n')
	b.WriteString(strings.Repeat("  ", level))
}

// writeObject writes keys in the given order.
func writeObject(b *bytes.Buffer, keys []string, get func(string) any, level int) error {
	if len(keys) == 0 {
		b.WriteString("{}")
		return nil
	}
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		newline(b, level+1)
		writeString(b, k)
		b.WriteString(": ")
		if err := encode(b, get(k), level+1); err != nil {
			return err
		}
	}
	newline(b, level)
	b.WriteByte('}')
	return nil
}

func writeList(b *bytes.Buffer, n int, at func(int) any, level int) error {
	if n == 0 {
		b.WriteString("[]")
		return nil
	}
	b.WriteByte('[')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		newline(b, level+1)
		if err := encode(b, at(i), level+1); err != nil {
			return err
		}
	}
	newline(b, level)
	b.WriteByte(']')
	return nil
}

func encode(b *bytes.Buffer, v any, level int) error {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(t))
	case string:
		writeString(b, t)
	case json.Number:
		s := t.String()
		if !json.Valid([]byte(s)) || strings.ContainsAny(s[:1], `"[{tfn`) {
			return errUnsupported
		}
		b.WriteString(s)
	case int:
		b.WriteString(strconv.Itoa(t))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case float64:
		s, err := formatFloat(t)
		if err != nil {
			return err
		}
		b.WriteString(s)
	case *Object:
		if t == nil {
			b.WriteString("null")
			return nil
		}
		return writeObject(b, t.keys, func(k string) any { return t.vals[k] }, level)
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		return writeObject(b, keys, func(k string) any { return t[k] }, level)
	case []any:
		return writeList(b, len(t), func(i int) any { return t[i] }, level)
	default:
		return encodeReflect(b, v, level)
	}
	return nil
}

// encodeReflect handles other slices and string-keyed maps (for example
// []map[string]any) and remaining scalar kinds.
func encodeReflect(b *bytes.Buffer, v any, level int) error {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			b.WriteString("null")
			return nil
		}
		return writeList(b, rv.Len(), func(i int) any { return rv.Index(i).Interface() }, level)
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return errUnsupported
		}
		if rv.IsNil() {
			b.WriteString("null")
			return nil
		}
		keys := make([]string, 0, rv.Len())
		for _, k := range rv.MapKeys() {
			keys = append(keys, k.String())
		}
		slices.Sort(keys)
		return writeObject(b, keys, func(k string) any {
			return rv.MapIndex(reflect.ValueOf(k).Convert(rv.Type().Key())).Interface()
		}, level)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32:
		b.WriteString(strconv.FormatInt(rv.Int(), 10))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b.WriteString(strconv.FormatUint(rv.Uint(), 10))
	case reflect.Float32:
		s, err := formatFloat(rv.Float())
		if err != nil {
			return err
		}
		b.WriteString(s)
	case reflect.Pointer:
		if rv.IsNil() {
			b.WriteString("null")
			return nil
		}
		return encode(b, rv.Elem().Interface(), level)
	default:
		return fmt.Errorf("%w: %T", errUnsupported, v)
	}
	return nil
}

// formatFloat mirrors Python's float repr; NaN and infinities are refused
// (allow_nan=False).
func formatFloat(f float64) (string, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "", errUnsupported
	}
	abs := math.Abs(f)
	switch {
	case abs != 0 && (abs < 1e-4 || abs >= 1e16):
		return strconv.FormatFloat(f, 'e', -1, 64), nil
	case f == math.Trunc(f):
		return strconv.FormatFloat(f, 'f', -1, 64) + ".0", nil
	}
	return strconv.FormatFloat(f, 'f', -1, 64), nil
}

// writeString escapes like Python's json encoder with ensure_ascii=False:
// only '"', '\\' and control characters below U+0020 are escaped.
func writeString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}
