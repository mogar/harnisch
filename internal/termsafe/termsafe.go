// Package termsafe escapes text before it is written to a terminal.
//
// Text from the model (or from a file the model read) can't be trusted to display honestly: escape
// sequences can move the cursor, rewrite earlier output, retitle the window or set the clipboard
// (OSC 52), and bidirectional overrides can make text read differently from what it is.
package termsafe

import (
	"fmt"
	"strings"
	"unicode"
)

// Text escapes control characters, except newline and tab, and bidirectional formatting characters.
// It is for prose such as the model's streamed reply, where other invisible characters (e.g. the
// zero-width joiners inside emoji) are harmless and escaping them would garble the output.
func Text(s string) string {
	if isPlain(s) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case isControl(r) || isBidi(r) || r == '\u2028' || r == '\u2029':
			escape(&b, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Strict escapes everything that could make a line differ from what it shows: control characters
// (tab excepted, newline included), invisible formatting characters (zero-width spaces, bidirectional
// overrides) and line or paragraph separators. Invalid UTF-8 is shown as \ufffd. It is for text the
// user must judge exactly, such as a command in a permission prompt.
func Strict(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteRune(r)
		case r == unicode.ReplacementChar:
			b.WriteString(`\ufffd`)
		case isControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r):
			escape(&b, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// isPlain reports whether s is printable ASCII plus newline and tab, the common case.
func isPlain(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || (c < 0x20 && c != '\n' && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

// isControl covers C0, DEL and C1 (which some terminals treat like ESC-prefixed sequences).
func isControl(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

func isBidi(r rune) bool {
	return (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069') || r == '\u200e' || r == '\u200f' || r == '\u061c'
}

func escape(b *strings.Builder, r rune) {
	if r < 0x80 {
		fmt.Fprintf(b, `\x%02x`, r)
	} else {
		fmt.Fprintf(b, `\u%04x`, r)
	}
}
