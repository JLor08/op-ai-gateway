// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package apt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func packagesOf(names ...string) []byte {
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "Package: %s\nFilename: pool/main/%s_1_amd64.deb\nSize: 1\nSHA256: %s\n\n", n, n, sha([]byte(n)))
	}
	return []byte(b.String())
}

func TestPoolCacheBound(t *testing.T) {
	e := newAptEnv(t, true)
	st := newState(3)
	env := e.env()
	a, b := packagesOf("a1", "a2"), packagesOf("b1", "b2")
	keyA, keyB := ByHashKey("noble", binDir, sha(a)), ByHashKey("noble", binDir, sha(b))
	for k, body := range map[string][]byte{keyA: a, keyB: b} {
		if _, err := env.PutArtifact(k, body, sha(body), nil); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	upA, upB := "https://archive.example.org/ubuntu/"+keyA, "https://archive.example.org/ubuntu/"+keyB
	for _, step := range []struct{ key, up string }{{keyA, upA}, {keyB, upB}, {keyB, upB}, {keyA, upA}} {
		idx := st.packagesIndex(ctx, env, step.key, "Packages", step.up)
		if idx == nil || len(idx.files) != 2 {
			t.Fatalf("index of %s: %+v", step.key, idx)
		}
	}
	if n := st.pools.parsed.Load(); n != 3 {
		t.Fatalf("parsed %d, want 3 (the first file evicted by the second)", n)
	}
	if st.packagesIndex(ctx, env, ByHashKey("noble", binDir, sha([]byte("none"))), "Packages", upA) != nil {
		t.Fatal("an index of a key not held")
	}
}

func TestParsePackages(t *testing.T) {
	fx := buildFixture(t, true)
	for name, body := range map[string][]byte{"Packages": fx.packages, "Packages.gz": fx.gz, "Packages.xz": fx.xz} {
		files, err := parsePackages(name, bytes.NewReader(body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		f, ok := files[helloPath]
		if len(files) != 1 || !ok || f.size != 12 || fmt.Sprintf("%x", f.sha[:]) != sha(helloDeb) {
			t.Fatalf("%s: %v", name, files)
		}
	}
	if _, err := parsePackages("Packages.xz", bytes.NewReader([]byte("not xz"))); err == nil {
		t.Error("a broken xz file parsed")
	}
	if _, err := parsePackages("Packages.bz2", bytes.NewReader([]byte("not bz2"))); err == nil {
		t.Error("a broken bz2 file parsed")
	}
	long := "Package: x\nDescription: " + strings.Repeat("a", maxLine) + "\n"
	if _, err := parsePackages("Packages", strings.NewReader(long)); err == nil {
		t.Error("a line over 1 MiB parsed")
	}
	bad := "Filename: pool/../x.deb\nSize: 1\nSHA256: " + sha(nil) + "\n\nFilename: pool/y.deb\nSize: -1\nSHA256: " + sha(nil) + "\n\nFilename: pool/z.deb\nSize: 1\nSHA256: zz\n"
	if files, err := parsePackages("Packages", strings.NewReader(bad)); err != nil || len(files) != 0 {
		t.Errorf("invalid stanzas: %v, %v", files, err)
	}
}

func TestDecompressLimit(t *testing.T) {
	r, err := decompress("Packages", strings.NewReader("0123456789"), 4)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	var total int
	for {
		n, err := r.Read(buf)
		total += n
		if err != nil {
			if !errors.Is(err, errTooLarge) {
				t.Fatalf("err %v after %d bytes, want errTooLarge", err, total)
			}
			break
		}
	}
	if total > 4 {
		t.Fatalf("read %d bytes past the limit", total)
	}
}
