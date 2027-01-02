package paths

import "testing"

func TestRel(t *testing.T) {
	tests := []struct {
		dir, path, rel string
		within         bool
	}{
		{"/ws", "/ws", ".", true},
		{"/ws", "/ws/a/b", "a/b", true},
		{"/", "/ws", "ws", true},
		{"/ws", "/ws/..a", "..a", true}, // a name, not a way out
		{"/ws", "/ws/...", "...", true},
		{"/ws", "/ws2", "", false}, // shares a prefix only
		{"/ws", "/", "", false},
		{"/ws/a", "/ws", "", false},
		{"/ws/a", "/ws/b", "", false},
		{"/ws", "a", "", false}, // a relative path's place isn't known
	}
	for _, tt := range tests {
		rel, ok := Rel(tt.dir, tt.path)
		if rel != tt.rel || ok != tt.within || Within(tt.dir, tt.path) != tt.within {
			t.Errorf("Rel(%q, %q) = %q, %v; want %q, %v", tt.dir, tt.path, rel, ok, tt.rel, tt.within)
		}
	}
}
