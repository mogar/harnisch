package termsafe

import "testing"

func TestText(t *testing.T) {
	tests := []struct{ in, want string }{
		{"plain text\n\tindented", "plain text\n\tindented"},
		{"emoji 👩‍💻 and accents é", "emoji 👩‍💻 and accents é"},       // the ZWJ inside the emoji is kept
		{"\x1b[2J\x1b[Hfake prompt", `\x1b[2J\x1b[Hfake prompt`},     // CSI: clear screen, home
		{"\x1b]52;c;ZWNobyBoaQ==\x07", `\x1b]52;c;ZWNobyBoaQ==\x07`}, // OSC 52 clipboard write
		{"over\rwrite", `over\x0dwrite`},
		{"c1 \u009b31m", `c1 \u009b31m`},
		{"bidi \u202eevil", `bidi \u202eevil`},
		{"del\x7f", `del\x7f`},
	}
	for _, tt := range tests {
		if got := Text(tt.in); got != tt.want {
			t.Errorf("Text(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestStrict(t *testing.T) {
	tests := []struct{ in, want string }{
		{"rm -rf build\tok", "rm -rf build\tok"},
		{"a\nb", `a\x0ab`},
		{"zero\u200bwidth", `zero\u200bwidth`},
		{"bad \xff byte", `bad \ufffd byte`},
		{"\x1b[31mred", `\x1b[31mred`},
	}
	for _, tt := range tests {
		if got := Strict(tt.in); got != tt.want {
			t.Errorf("Strict(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
