package main

import (
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeFileName(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{name: "plain", in: "report.pdf", want: "report.pdf"},
		{name: "unicode kept", in: "informe año 2024.pdf", want: "informe año 2024.pdf"},
		{name: "unix traversal", in: "../../etc/passwd", want: "_.._etc_passwd"},
		{name: "windows traversal", in: `..\..\boot.ini`, want: "_.._boot.ini"},
		{name: "absolute path", in: "/etc/shadow", want: "_etc_shadow"},
		{name: "dot dot", in: "..", want: fallbackName},
		{name: "single dot", in: ".", want: fallbackName},
		{name: "hidden file", in: ".bashrc", want: "bashrc"},
		{name: "many leading dots", in: "...secret.pdf", want: "secret.pdf"},
		{name: "trailing dots and spaces", in: "file.pdf. . ", want: "file.pdf"},
		{name: "empty", in: "", want: fallbackName},
		{name: "only spaces", in: "   ", want: fallbackName},
		{name: "only separators", in: "///", want: "___"},
		{name: "control chars", in: "a\x00b\x1bc\x7fd\n.pdf", want: "abcd.pdf"},
		{name: "terminal escape", in: "\x1b[31mred\x1b[0m.pdf", want: "[31mred[0m.pdf"},
		{name: "bidi override", in: "invoice\u202efdp.exe", want: "invoicefdp.exe"},
		{name: "zero width", in: "a\u200bb.pdf", want: "ab.pdf"},
		{name: "windows reserved chars", in: `a:b*c?d"e<f>g|h.pdf`, want: "a_b_c_d_e_f_g_h.pdf"},
		{name: "tab dropped", in: "a\tb.pdf", want: "ab.pdf"},
		{name: "invalid utf8", in: "a\xffb.pdf", want: "a_b.pdf"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeFileName(tt.in)
			assertEqual(t, got, tt.want)
			assertSafeName(t, got)
		})
	}
}

func TestSanitizeFileNameOverlong(t *testing.T) {
	tests := []struct {
		name, in, wantSuffix string
	}{
		{name: "ascii with extension", in: strings.Repeat("a", 1000) + ".pdf", wantSuffix: ".pdf"},
		{name: "multibyte with extension", in: strings.Repeat("ñ", 500) + ".pdf", wantSuffix: ".pdf"},
		{name: "emoji no extension", in: strings.Repeat("😀", 300), wantSuffix: "😀"},
		{name: "huge extension dropped", in: "a." + strings.Repeat("x", 500), wantSuffix: "x"},
		{name: "dots only after cut", in: strings.Repeat(".", 300) + "a", wantSuffix: "a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeFileName(tt.in)
			if len(got) > maxNameBytes {
				t.Errorf("len = %d, want <= %d", len(got), maxNameBytes)
			}
			if !strings.HasSuffix(got, tt.wantSuffix) {
				t.Errorf("got %q, want suffix %q", got, tt.wantSuffix)
			}
			assertSafeName(t, got)
		})
	}
}

func assertSafeName(t *testing.T, s string) {
	t.Helper()
	if s == "" || s == "." || s == ".." || strings.HasPrefix(s, ".") {
		t.Errorf("unsafe name %q", s)
	}
	if strings.ContainsAny(s, `/\`) || filepath.Base(s) != s || !filepath.IsLocal(s) {
		t.Errorf("name %q is not a single local element", s)
	}
	if !utf8.ValidString(s) {
		t.Errorf("name %q is not valid UTF-8", s)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			t.Errorf("name %q contains control character %U", s, r)
		}
	}
}

func TestFinalFileName(t *testing.T) {
	assertEqual(t, finalFileName(1234567890, 42, "../x.pdf"), "1234567890_42__x.pdf")
	assertEqual(t, finalFileName(1, 2, ""), "1_2_file")
	long := finalFileName(9223372036854775807, 2147483647, strings.Repeat("a", 1000))
	if len(long) > 255 {
		t.Errorf("final name has %d bytes, want <= 255", len(long))
	}
}

func TestMimeMatches(t *testing.T) {
	tests := []struct {
		want, got string
		match     bool
	}{
		{"application/pdf", "application/pdf", true},
		{"application/pdf", "Application/PDF", true},
		{"application/pdf", "application/pdf; charset=binary", true},
		{"application/pdf", "application/zip", false},
		{"application/pdf", "", false},
		{"", "application/zip", true},
		{"", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.want+"|"+tt.got, func(t *testing.T) {
			assertEqual(t, mimeMatches(tt.want, tt.got), tt.match)
		})
	}
}

func TestDownloadDecision(t *testing.T) {
	tests := []struct {
		name       string
		p          protection
		allowed    bool
		wantReason string
	}{
		{name: "unprotected", p: protection{}, allowed: true},
		{name: "channel protected", p: protection{ChannelNoforwards: true}, wantReason: "channel"},
		{name: "message protected", p: protection{MessageNoforwards: true}, wantReason: "message"},
		{name: "both protected", p: protection{ChannelNoforwards: true, MessageNoforwards: true}, wantReason: "channel"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allowed, reason := downloadDecision(tt.p)
			assertEqual(t, allowed, tt.allowed)
			if !strings.Contains(reason, tt.wantReason) {
				t.Errorf("reason = %q, want containing %q", reason, tt.wantReason)
			}
			if allowed != (reason == "") {
				t.Errorf("allowed=%t but reason=%q", allowed, reason)
			}
		})
	}
}
