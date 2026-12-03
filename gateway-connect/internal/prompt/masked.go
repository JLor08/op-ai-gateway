// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prompt

import (
	"io"
	"strings"
)

// ReadMasked is a minimal line editor for secrets. It echoes one '*' per
// accepted character and never the character itself. The terminal is expected
// to be in raw mode, where "\n" is not translated, so line ends are written as
// "\r\n" explicitly.
func ReadMasked(in io.ByteReader, out io.Writer) (string, error) {
	m := &maskedLine{in: in, out: out}
	for {
		key := keyAbort
		if b, err := in.ReadByte(); err == nil {
			key = m.handle(b)
		}
		switch key {
		case keyEnter:
			_, _ = io.WriteString(out, "\r\n")
			return string(m.buf), nil
		case keyAbort:
			_, _ = io.WriteString(out, "\r\n")
			return "", ErrAborted
		case keyContinue:
		}
	}
}

// keyOutcome is what one input byte does to the masked line.
type keyOutcome int

const (
	keyContinue keyOutcome = iota
	keyEnter
	keyAbort
)

// maskedLine is the state of one ReadMasked call.
type maskedLine struct {
	in      io.ByteReader
	out     io.Writer
	buf     []byte
	inPaste bool
}

// handle applies one input byte.
func (m *maskedLine) handle(b byte) keyOutcome {
	switch {
	case b >= 0x20 && b <= 0x7e:
		m.buf = append(m.buf, b)
		_, _ = io.WriteString(m.out, "*")
	case b == 0x7f || b == 0x08:
		if len(m.buf) > 0 {
			m.buf = m.buf[:len(m.buf)-1]
			_, _ = io.WriteString(m.out, "\b \b")
		}
	case b == '\r' || b == '\n':
		if !m.inPaste {
			return keyEnter
		}
	case b == 0x03:
		return keyAbort
	case b == 0x04:
		if len(m.buf) == 0 {
			return keyAbort
		}
	case b == 0x1b:
		return m.escape()
	}
	return keyContinue
}

// escape consumes an escape sequence and tracks bracketed-paste mode.
func (m *maskedLine) escape() keyOutcome {
	seq, err := readEscape(m.in)
	if err != nil {
		return keyAbort
	}
	switch seq {
	case "[200~":
		m.inPaste = true
	case "[201~":
		m.inPaste = false
	}
	return keyContinue
}

// readEscape consumes the rest of an escape sequence after ESC and returns it
// (without the ESC). Unknown shapes consume only the byte that identified them.
func readEscape(in io.ByteReader) (string, error) {
	b, err := in.ReadByte()
	if err != nil {
		return "", err
	}
	switch b {
	case 'O':
		c, err := in.ReadByte()
		if err != nil {
			return "", err
		}
		return "O" + string(c), nil
	case '[':
		var sb strings.Builder
		sb.WriteByte('[')
		for {
			c, err := in.ReadByte()
			if err != nil {
				return "", err
			}
			sb.WriteByte(c)
			if c >= 0x40 && c <= 0x7e {
				return sb.String(), nil
			}
		}
	}
	return "", nil
}
