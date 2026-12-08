package filestore

import (
	"fmt"
	"mime"
	"regexp"
	"strconv"
	"strings"
)

// storedPathRe matches the paths FinalPath builds, and nothing else: Delete
// and Exists refuse any other path.
var storedPathRe = regexp.MustCompile(`^-?[0-9]{1,19}/[0-9]{1,19}-[0-9]{1,19}(\.[a-z0-9]{1,10})?$`)

// fallbackExtension is used when neither the MIME type nor the original
// name gives an allowed extension.
const fallbackExtension = "bin"

// mimeExtensions maps the MIME types this service stores to their
// extension. Its values are the only extensions a stored file ever gets,
// besides fallbackExtension.
var mimeExtensions = map[string]string{
	"application/pdf":                         "pdf",
	"application/epub+zip":                    "epub",
	"application/zip":                         "zip",
	"application/x-zip-compressed":            "zip",
	"application/vnd.rar":                     "rar",
	"application/x-rar-compressed":            "rar",
	"application/x-7z-compressed":             "7z",
	"application/gzip":                        "gz",
	"application/x-mobipocket-ebook":          "mobi",
	"application/vnd.amazon.ebook":            "azw",
	"application/x-fictionbook+xml":           "fb2",
	"image/vnd.djvu":                          "djvu",
	"image/x-djvu":                            "djvu",
	"application/msword":                      "doc",
	"application/vnd.ms-excel":                "xls",
	"application/vnd.ms-powerpoint":           "ppt",
	"application/rtf":                         "rtf",
	"text/plain":                              "txt",
	"text/csv":                                "csv",
	"text/markdown":                           "md",
	"application/json":                        "json",
	"image/jpeg":                              "jpg",
	"image/png":                               "png",
	"image/gif":                               "gif",
	"image/webp":                              "webp",
	"audio/mpeg":                              "mp3",
	"audio/ogg":                               "ogg",
	"audio/mp4":                               "m4a",
	"video/mp4":                               "mp4",
	"video/x-matroska":                        "mkv",
	"video/webm":                              "webm",
	"application/vnd.oasis.opendocument.text": "odt",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   "docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         "xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": "pptx",
}

// allowedExtensions is the set of mimeExtensions' values.
var allowedExtensions = func() map[string]bool {
	m := make(map[string]bool, len(mimeExtensions))
	for _, ext := range mimeExtensions {
		m[ext] = true
	}
	return m
}()

// extension picks an allowed extension: from the MIME type when it is in
// mimeExtensions, else from the original file name when its extension,
// lower-cased, is one of mimeExtensions' values. Anything else gets
// fallbackExtension, so no file is ever stored as .exe, .html, .sh or
// similar. Both inputs are untrusted.
func extension(mimeType, originalName string) string {
	if mt, _, err := mime.ParseMediaType(mimeType); err == nil {
		if ext, ok := mimeExtensions[mt]; ok {
			return ext
		}
	}
	// The base name under either separator: only the part after the last
	// dot of the last element counts.
	name := originalName
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		if ext := strings.ToLower(name[i+1:]); allowedExtensions[ext] {
			return ext
		}
	}
	return fallbackExtension
}

// FinalPath builds the relative path of a stored file from IDs only:
// <channel_id>/<message_id>-<document_id>.<ext>, the extension from the
// allowlist.
func FinalPath(channelID, messageID, documentID int64, mimeType, originalName string) (string, error) {
	if messageID <= 0 {
		return "", fmt.Errorf("invalid message ID %d", messageID)
	}
	if documentID < 0 {
		// Telegram document IDs are positive in practice; a negative one
		// would need a different path shape.
		return "", fmt.Errorf("invalid document ID %d", documentID)
	}
	p := strconv.FormatInt(channelID, 10) + "/" + strconv.FormatInt(messageID, 10) + "-" + strconv.FormatInt(documentID, 10) +
		"." + extension(mimeType, originalName)
	if !storedPathRe.MatchString(p) {
		return "", fmt.Errorf("built an invalid path %q", p)
	}
	return p, nil
}

// checkStoredPath refuses anything FinalPath could not have built.
func checkStoredPath(p string) error {
	if !storedPathRe.MatchString(p) {
		// The value is not echoed: it did not come from FinalPath.
		return ErrInvalidPath
	}
	return nil
}
