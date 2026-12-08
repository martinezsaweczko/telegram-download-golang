package filestore

import (
	"strings"
	"testing"
)

func TestExtension(t *testing.T) {
	tests := []struct {
		name, mime, file, want string
	}{
		{name: "pdf by MIME", mime: "application/pdf", file: "x.exe", want: "pdf"},
		{name: "MIME with parameters", mime: "application/pdf; charset=binary", want: "pdf"},
		{name: "MIME case", mime: "Application/PDF", want: "pdf"},
		{name: "docx", mime: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", want: "docx"},
		{name: "unknown MIME uses an allowed name extension", mime: "application/octet-stream", file: "Book.DJVU", want: "djvu"},
		{name: "name extension not allowed", mime: "application/octet-stream", file: "run.exe", want: "bin"},
		{name: "traversal", mime: "", file: "../../etc/passwd", want: "bin"},
		{name: "traversal with extension", file: "../../etc/cron.d", want: "bin"},
		{name: "absolute path", file: "/var/lib/x.pdf", want: "pdf"},
		{name: "windows separators", file: `C:\Windows\system32\evil.bat`, want: "bin"},
		{name: "windows separators, allowed", file: `C:\x\book.epub`, want: "epub"},
		{name: "windows separator in extension", file: `a.p\df`, want: "bin"},
		{name: "NUL", file: "a.pd\x00f", want: "bin"},
		{name: "NUL after dot", file: "a.\x00", want: "bin"},
		{name: "too long", file: "a.abcdefghijk", want: "bin"},
		{name: "unicode", file: "книга.пдф", want: "bin"},
		{name: "unicode lookalike", file: "x.ｐｄｆ", want: "bin"},
		{name: "hidden file", file: ".bashrc", want: "bin"},
		{name: "trailing dot", file: "name.", want: "bin"},
		{name: "no extension", file: "README", want: "bin"},
		{name: "spaces", file: "a.p f", want: "bin"},
		{name: "double extension", file: "a.pdf.sh", want: "bin"},
		{name: "html", file: "page.html", want: "bin"},
		{name: "svg", mime: "image/svg+xml", file: "x.svg", want: "bin"},
		{name: "very long name", file: strings.Repeat("a", 100_000) + ".pdf", want: "pdf"},
		{name: "hostile MIME", mime: "../../x", file: "", want: "bin"},
		{name: "empty", want: "bin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extension(tt.mime, tt.file); got != tt.want {
				t.Errorf("extension(%q, %q) = %q, want %q", tt.mime, tt.file, got, tt.want)
			}
		})
	}
}

func TestFinalPath(t *testing.T) {
	tests := []struct {
		channel, message, document int64
		mime, name                 string
		want                       string
		wantErr                    bool
	}{
		{channel: 1001, message: 42, document: 777, mime: "application/pdf", name: "../../x", want: "1001/42-777.pdf"},
		{channel: 1001, message: 42, document: 777, name: "noext", want: "1001/42-777.bin"},
		{channel: 1001, message: 42, document: 777, name: "x.sh", want: "1001/42-777.bin"},
		{channel: -100123, message: 1, document: 2, mime: "text/plain", want: "-100123/1-2.txt"},
		{channel: 9223372036854775807, message: 9223372036854775807, document: 9223372036854775807, want: "9223372036854775807/9223372036854775807-9223372036854775807.bin"},
		{channel: 1, message: 0, document: 1, wantErr: true},
		{channel: 1, message: 1, document: -1, wantErr: true},
	}
	for _, tt := range tests {
		got, err := FinalPath(tt.channel, tt.message, tt.document, tt.mime, tt.name)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("FinalPath(%d, %d, %d, %q, %q) = %q, %v; want %q", tt.channel, tt.message, tt.document, tt.mime, tt.name, got, err, tt.want)
		}
		if err == nil && checkStoredPath(got) != nil {
			t.Errorf("checkStoredPath(%q) refuses a built path", got)
		}
	}
}

// Every allowed extension fits the stored path shape.
func TestAllowedExtensionsFitStoredPaths(t *testing.T) {
	for ext := range allowedExtensions {
		if p := "1/1-1." + ext; checkStoredPath(p) != nil {
			t.Errorf("extension %q builds a path checkStoredPath refuses", ext)
		}
	}
	if checkStoredPath("1/1-1."+fallbackExtension) != nil {
		t.Error("the fallback extension builds a refused path")
	}
}
