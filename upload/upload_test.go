package upload

import "testing"

func TestDetectMediaType(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if mt := DetectMediaType(png); mt != "image/png" {
		t.Fatalf("expected image/png, got %q", mt)
	}
	jpg := []byte{0xff, 0xd8, 0xff, 0x00}
	if mt := DetectMediaType(jpg); mt != "image/jpeg" {
		t.Fatalf("expected image/jpeg, got %q", mt)
	}
	gif := []byte{'G', 'I', 'F', '8', '9', 'a'}
	if mt := DetectMediaType(gif); mt != "image/gif" {
		t.Fatalf("expected image/gif, got %q", mt)
	}
	pdf := []byte{'%', 'P', 'D', 'F', '-'}
	if mt := DetectMediaType(pdf); mt != "application/pdf" {
		t.Fatalf("expected application/pdf, got %q", mt)
	}
}
