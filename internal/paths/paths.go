// Package paths decides whether one path lies inside another. Permission and sandbox decisions rest on the
// answer, so there is one implementation of it.
//
// It compares names only. Resolve symlinks first if where a path really leads matters.
package paths

import "path/filepath"

// Within reports whether path is dir or lies below it. Both must be absolute and clean.
func Within(dir, path string) bool {
	_, ok := Rel(dir, path)
	return ok
}

// Rel returns path relative to dir ("." for dir itself), and whether path is dir or lies below it; if not,
// it returns "". Both must be absolute and clean.
func Rel(dir, path string) (string, bool) {
	rel, err := filepath.Rel(dir, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}
