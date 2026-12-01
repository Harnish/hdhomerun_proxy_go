package main

import "testing"

func TestValidateDeviceID(t *testing.T) {
	tests := []struct {
		id    string
		valid bool
	}{
		{"10AB2A5F", true},  // a real HDFX-4K
		{"10ab2a5f", true},  // case-insensitive
		{"101234AB", false}, // the old hard-coded fallback: bad checksum
		{"1072ABCD", false}, // the old docs example: bad checksum
		{"10AB2A5E", false}, // one nibble off
		{"12345", false},
		{"123456789", false},
		{"1234567G", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := ValidateDeviceID(tt.id); got != tt.valid {
			t.Errorf("ValidateDeviceID(%q) = %v, want %v", tt.id, got, tt.valid)
		}
	}
}

func TestNewDeviceID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		id := NewDeviceID()
		if !ValidateDeviceID(id) {
			t.Fatalf("NewDeviceID() = %q, fails checksum", id)
		}
		if id[:2] != "10" {
			t.Fatalf("NewDeviceID() = %q, want 10 prefix like real devices", id)
		}
		seen[id] = true
	}
	// 20 random bits: a few collisions in 1000 draws are possible, not dozens.
	if len(seen) < 990 {
		t.Errorf("only %d distinct IDs in 1000 draws", len(seen))
	}
}
