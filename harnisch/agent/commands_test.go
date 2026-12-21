package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestCommandTableIsConsistent(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range commands() {
		for _, name := range append([]string{c.name}, c.aliases...) {
			if name == "" || strings.ContainsAny(name, "/ ") {
				t.Errorf("bad command name %q", name)
			}
			if seen[name] {
				t.Errorf("/%s is defined twice", name)
			}
			seen[name] = true
		}
		if c.help == "" || c.run == nil {
			t.Errorf("/%s has no help or no handler", c.name)
		}
		if a := c.args; a != "" && !(strings.HasPrefix(a, "<") && strings.HasSuffix(a, ">")) &&
			!(strings.HasPrefix(a, "[") && strings.HasSuffix(a, "]")) {
			t.Errorf("/%s: args %q should be <required> or [optional]", c.name, a)
		}
	}
}

func TestHelpListsEveryCommand(t *testing.T) {
	var out bytes.Buffer
	r := &repl{out: &out}
	if err := r.runCommand("/help"); err != nil {
		t.Fatal(err)
	}
	for _, c := range commands() {
		if !strings.Contains(out.String(), c.usage()+" ") || !strings.Contains(out.String(), c.help) {
			t.Errorf("/help doesn't list %s:\n%s", c.usage(), out.String())
		}
	}
	if !strings.Contains(out.String(), "(also /exit)") {
		t.Errorf("/help doesn't list aliases:\n%s", out.String())
	}
}

func TestDispatch(t *testing.T) {
	for _, line := range []string{"/quit", "/exit"} {
		if err := (&repl{out: &bytes.Buffer{}}).runCommand(line); !errors.Is(err, errQuit) {
			t.Errorf("%s: err = %v, want errQuit", line, err)
		}
	}
	// Usage errors are caught before the handler runs (the repl here has nothing for one to use).
	for line, want := range map[string]string{
		"/nope":     "unknown command /nope; /help lists the commands",
		"/usage x":  "/usage takes no argument",
		"/revoke":   "usage: /revoke <tool|all>",
		"/revoke  ": "usage: /revoke <tool|all>",
	} {
		var out bytes.Buffer
		if err := (&repl{out: &out}).runCommand(strings.TrimSpace(line)); err != nil {
			t.Errorf("%s: err = %v", line, err)
		}
		if got := strings.TrimSpace(out.String()); got != want {
			t.Errorf("%s: output = %q, want %q", line, got, want)
		}
	}
}

func TestIsCommand(t *testing.T) {
	for line, want := range map[string]bool{
		"/help":                     true,
		"/compact the parser tests": true,
		"/etc/hosts looks wrong":    false,
		"hello /help":               false,
		"/":                         true, // reported as an unknown command rather than sent
	} {
		if got := isCommand(line); got != want {
			t.Errorf("isCommand(%q) = %v", line, got)
		}
	}
}
