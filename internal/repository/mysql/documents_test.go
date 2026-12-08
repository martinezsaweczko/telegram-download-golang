package mysql

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateRunes(t *testing.T) {
	tests := []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abcdef", 3, "abc"},
		{"ñañaña", 4, "ñaña"},
		{"日本語", 2, "日本"},
		{"a\xffb", 3, "a�b"},
		{"", 3, ""},
	}
	for _, tt := range tests {
		if got := truncateRunes(tt.in, tt.n); got != tt.want {
			t.Errorf("truncateRunes(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
		}
	}
}

func TestTruncateBytes(t *testing.T) {
	tests := []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abcdef", 3, "abc"},
		// "ñ" is two bytes: never split it.
		{"añb", 2, "a"},
		{"añb", 3, "añ"},
		{"日本", 4, "日"},
		{"a\xff", 10, "a�"},
	}
	for _, tt := range tests {
		got := truncateBytes(tt.in, tt.n)
		if got != tt.want || !utf8.ValidString(got) || len(got) > tt.n {
			t.Errorf("truncateBytes(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
		}
	}
	long := strings.Repeat("é", maxTextBytes)
	if got := truncateBytes(long, maxTextBytes); len(got) > maxTextBytes || !utf8.ValidString(got) {
		t.Errorf("truncateBytes(long) has %d bytes", len(got))
	}
}
