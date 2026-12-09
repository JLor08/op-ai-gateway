package wslentry

import "testing"

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		entry, distro, path string
		ok                  bool
	}{
		{"wsl://Ubuntu-24.04/home/ai/vllm-env/bin/vllm", "Ubuntu-24.04", "/home/ai/vllm-env/bin/vllm", true},
		{"wsl://Ubuntu-24.04/", "Ubuntu-24.04", "/", true},
		{"WSL://Ubuntu-24.04/x", "", "", false},
		{"wsl:/Ubuntu/x", "", "", false},
		{"wsl://Ubuntu-24.04", "", "", false},
		{"wsl:///x", "", "", false},
		{"wsl://-bad/x", "", "", false},
		{`wsl://Ubuntu-24.04\home\x`, "", "", false},
		{`wsl://Ubuntu-24.04/home\x`, "", "", false},
		{"wsl://Ubuntu/a\x00b", "", "", false},
		{"/usr/bin/x", "", "", false},
		{`C:\x.exe`, "", "", false},
	} {
		d, p, ok := Parse(tc.entry)
		if d != tc.distro || p != tc.path || ok != tc.ok {
			t.Errorf("Parse(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.entry, d, p, ok, tc.distro, tc.path, tc.ok)
		}
		wantIs := len(tc.entry) >= 6 && tc.entry[:6] == "wsl://"
		if Is(tc.entry) != wantIs {
			t.Errorf("Is(%q) = %v, want %v", tc.entry, !wantIs, wantIs)
		}
	}
}

func TestParseRunning(t *testing.T) {
	utf16 := "\xff\xfeU\x00b\x00u\x00n\x00t\x00u\x00\r\x00\n\x00D\x00e\x00b\x00i\x00a\x00n\x00\r\x00\n\x00"
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{"plain", "Ubuntu-24.04\nDebian\n", []string{"ubuntu-24.04", "debian"}},
		{"crlf and blanks", "Ubuntu-24.04\r\n\r\n  \r\nDebian\r\n", []string{"ubuntu-24.04", "debian"}},
		{"bom", "\uFEFFUbuntu-24.04\n", []string{"ubuntu-24.04"}},
		{"case folded", "UBUNTU-24.04\n", []string{"ubuntu-24.04"}},
		{"utf16 as bytes", utf16, []string{"ubuntu", "debian"}},
		{"empty", "", nil},
	} {
		got := ParseRunning([]byte(tc.in))
		if len(got) != len(tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
		for _, n := range tc.want {
			if !got[n] {
				t.Errorf("%s: %q missing from %v", tc.name, n, got)
			}
		}
	}
}

func TestUserRefused(t *testing.T) {
	for user, want := range map[string]bool{
		"": true, "root": true, "0": true, "00": true, "000": true,
		"ai": false, "10": false, "01": false, "Root": false, "rooted": false,
	} {
		if got := UserRefused(user); got != want {
			t.Errorf("UserRefused(%q) = %v, want %v", user, got, want)
		}
	}
}

func TestHelperArgs(t *testing.T) {
	got := HelperArgs("ai", "Ubuntu-24.04", "/opt/agent", "install-helper", "version")
	want := []string{"-d", "Ubuntu-24.04", "-u", "ai", "--cd", "/", "--exec", "/opt/agent", "install-helper", "version"}
	if len(got) != len(want) {
		t.Fatalf("HelperArgs = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("HelperArgs = %q, want %q", got, want)
		}
	}
}
