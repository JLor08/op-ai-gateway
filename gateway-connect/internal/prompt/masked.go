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
	var buf []byte
	inPaste := false
	abort := func() (string, error) {
		_, _ = io.WriteString(out, "\r\n")
		return "", ErrAborted
	}
	for {
		b, err := in.ReadByte()
		if err != nil {
			return abort()
		}
		switch {
		case b >= 0x20 && b <= 0x7e:
			buf = append(buf, b)
			_, _ = io.WriteString(out, "*")
		case b == 0x7f || b == 0x08:
			if len(buf) > 0 {
				buf = buf[:len(buf)-1]
				_, _ = io.WriteString(out, "\b \b")
			}
		case b == '\r' || b == '\n':
			if inPaste {
				continue
			}
			_, _ = io.WriteString(out, "\r\n")
			return string(buf), nil
		case b == 0x03:
			return abort()
		case b == 0x04:
			if len(buf) == 0 {
				return abort()
			}
		case b == 0x1b:
			seq, err := readEscape(in)
			if err != nil {
				return abort()
			}
			switch seq {
			case "[200~":
				inPaste = true
			case "[201~":
				inPaste = false
			}
		}
	}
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
