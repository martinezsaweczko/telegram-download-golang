package main

import (
	"fmt"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxNameBytes bounds the sanitized name. With the "<channelID>_<messageID>_"
	// prefix (at most 41 bytes) the result stays below the 255-byte limit of
	// common file systems.
	maxNameBytes = 200
	// maxExtBytes is the longest extension kept when truncating.
	maxExtBytes = 16
	// fallbackName replaces names that sanitize to nothing.
	fallbackName = "file"
)

// sanitizeFileName turns an untrusted Telegram file name into a single,
// harmless path element: no separators, no control or format characters
// (including bidi overrides), no leading dots, no trailing dots or spaces,
// valid UTF-8 and at most maxNameBytes bytes.
func sanitizeFileName(name string) string {
	name = strings.ToValidUTF8(name, "_")
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == '/' || r == '\\':
			b.WriteRune('_')
		case strings.ContainsRune(`:*?"<>|`, r):
			b.WriteRune('_')
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			// Dropped: control characters and invisible format characters.
		case unicode.IsSpace(r):
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	name = strings.Trim(b.String(), " ")
	name = strings.TrimLeft(name, ". ")
	name = strings.TrimRight(name, ". ")
	if name == "" {
		return fallbackName
	}
	return truncateName(name, maxNameBytes)
}

// truncateName shortens name to at most limit bytes on a rune boundary,
// keeping a short extension.
func truncateName(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	ext := path.Ext(name)
	if len(ext) > maxExtBytes || len(ext) == len(name) {
		ext = ""
	}
	stem := name[:len(name)-len(ext)]
	keep := limit - len(ext)
	for keep > 0 && !utf8.RuneStart(stem[keep]) {
		keep--
	}
	stem = strings.TrimRight(stem[:keep], ". ")
	if stem == "" {
		stem = fallbackName
	}
	return stem + ext
}

// finalFileName builds the stored name from IDs and the sanitized original.
func finalFileName(channelID int64, messageID int, original string) string {
	return fmt.Sprintf("%d_%d_%s", channelID, messageID, sanitizeFileName(original))
}

// mimeMatches reports whether got matches the wanted MIME type, ignoring
// case and parameters. An empty want matches everything.
func mimeMatches(want, got string) bool {
	if want == "" {
		return true
	}
	got, _, _ = strings.Cut(got, ";")
	return strings.EqualFold(strings.TrimSpace(want), strings.TrimSpace(got))
}

// protection is the content protection state relevant to a download.
type protection struct {
	ChannelNoforwards bool
	MessageNoforwards bool
}

// downloadDecision reports whether content may be downloaded and, if not,
// why. Telegram does not set the message flag for channel-wide protection,
// so both flags are checked. There is no override.
func downloadDecision(p protection) (allowed bool, reason string) {
	switch {
	case p.ChannelNoforwards:
		return false, "channel has content protection (noforwards)"
	case p.MessageNoforwards:
		return false, "message has content protection (noforwards)"
	default:
		return true, ""
	}
}
