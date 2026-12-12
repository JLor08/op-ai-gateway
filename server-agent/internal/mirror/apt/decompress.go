// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package apt

import (
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"io"
	"strings"

	"github.com/ulikunitz/xz"
)

const (
	// maxDecompressed bounds what one Packages file decompresses to.
	maxDecompressed = 512 << 20
	// maxXZDict bounds the dictionary an xz block may declare (xz -9 uses
	// 64 MiB), so a crafted header cannot make the reader allocate more.
	maxXZDict = 64 << 20
)

// errTooLarge: a file decompresses to more than the limit.
var errTooLarge = errors.New("apt: decompressed file too large")

// decompress returns the decompressed content of r by the file name's
// extension (.xz, .gz, .bz2, else as it is), failing with errTooLarge once
// more than limit bytes come out.
func decompress(name string, r io.Reader, limit int64) (io.Reader, error) {
	var out io.Reader
	switch {
	case strings.HasSuffix(name, ".xz"):
		xr, err := xz.ReaderConfig{DictCap: maxXZDict}.NewReader(r)
		if err != nil {
			return nil, err
		}
		out = xr
	case strings.HasSuffix(name, ".gz"):
		gr, err := gzip.NewReader(r)
		if err != nil {
			return nil, err
		}
		out = gr
	case strings.HasSuffix(name, ".bz2"):
		out = bzip2.NewReader(r)
	default:
		out = r
	}
	return &limitedReader{r: out, left: limit}, nil
}

// limitedReader reads at most left bytes from r, then fails with
// errTooLarge if r has more (io.LimitReader would end silently, and a
// truncated file must not parse as a complete one).
type limitedReader struct {
	r    io.Reader
	left int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.left <= 0 {
		var one [1]byte
		if n, err := l.r.Read(one[:]); n > 0 {
			return 0, errTooLarge
		} else if err != nil {
			return 0, err
		}
		return 0, nil
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.r.Read(p)
	l.left -= int64(n)
	return n, err
}
