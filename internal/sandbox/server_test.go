package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// As TestCommandPassesNoEnvironment, for servers.
func TestServerPassesNoEnvironment(t *testing.T) {
	t.Setenv("HARNISCH_TEST_KEY", "should-not-leak")
	bwrap := filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(bwrap, []byte("#!/bin/sh\necho started >&2\n/usr/bin/env >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := Server{Command: "/bin/true", HomeDir: t.TempDir(), Bwrap: bwrap}.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	select {
	case <-p.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the stand-in for bwrap didn't exit")
	}
	if got := p.Stderr(); !strings.Contains(got, "started") || strings.Contains(got, "should-not-leak") {
		t.Errorf("bwrap's environment:\n%s", got)
	}
}
