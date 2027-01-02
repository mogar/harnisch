// Package text shortens text without cutting a character in half. Half a character is invalid UTF-8, which
// JSON encoding replaces and some providers refuse.
package text

import "unicode/utf8"

// Head returns the start of s: at most n bytes, ending at a character boundary.
func Head(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := max(n, 0)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Tail returns the end of s: at most n bytes, starting at a character boundary.
func Tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := len(s) - max(n, 0)
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:]
}
