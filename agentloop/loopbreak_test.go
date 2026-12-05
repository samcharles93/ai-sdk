package agentloop

import "testing"

// The breaker compares normalised tool-call keys, so the same arguments must
// always normalise to the same key even when the argument object has many keys.
func TestParseToolCallKeyCanonical(t *testing.T) {
	tests := []struct {
		name string
		args string
	}{
		{"three keys", `{"path":"f.txt","mode":"read","limit":3}`},
		{"justification", `{"path":"f.txt","mode":"read","limit":3,"repeat_justification":"polling"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, _ := parseToolCallKey("read", tt.args)
			for i := range 100 {
				got, _ := parseToolCallKey("read", tt.args)
				if got != first {
					t.Fatalf("key %d = %s, want %s", i, got, first)
				}
			}
		})
	}
}
