package upload

import "bytes"

// DetectMediaType attempts to identify common media types by inspecting
// the initial bytes of the provided data. Returns an empty string when
// the type is unknown.
func DetectMediaType(data []byte) string {
	if len(data) >= 8 && bytes.Equal(data[:8], []byte("\x89PNG\r\n\x1a\n")) {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg"
	}
	if len(data) >= 4 && bytes.Equal(data[:4], []byte("GIF8")) {
		return "image/gif"
	}
	if len(data) >= 4 && data[0] == '%' && data[1] == 'P' && data[2] == 'D' && data[3] == 'F' {
		return "application/pdf"
	}
	// Fallback to empty string
	return ""
}
