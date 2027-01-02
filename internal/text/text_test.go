package text

import "testing"

func TestHeadAndTail(t *testing.T) {
	tests := []struct {
		s          string
		n          int
		head, tail string
	}{
		{"", 0, "", ""},
		{"abc", 3, "abc", "abc"},
		{"abc", 2, "ab", "bc"},
		{"abc", 0, "", ""},
		{"abc", -1, "", ""},
		{"é", 1, "", ""}, // 2 bytes
		{"aéb", 2, "a", "b"},
		{"aéb", 3, "aé", "éb"},
		{"😀😀", 7, "😀", "😀"}, // 4 bytes each
		{"😀😀", 4, "😀", "😀"},
	}
	for _, tt := range tests {
		if got := Head(tt.s, tt.n); got != tt.head {
			t.Errorf("Head(%q, %d) = %q, want %q", tt.s, tt.n, got, tt.head)
		}
		if got := Tail(tt.s, tt.n); got != tt.tail {
			t.Errorf("Tail(%q, %d) = %q, want %q", tt.s, tt.n, got, tt.tail)
		}
	}
}
