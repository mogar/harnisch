package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/tool"
)

func TestSystemPromptIncludesInstructions(t *testing.T) {
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	if err := os.MkdirAll(filepath.Join(config, "harnisch"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "harnisch", "AGENTS.md"), []byte("USER RULES\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("PROJECT RULES\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := tool.NewRoot(ws)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	got := systemPrompt(root, 0, &out)
	if !strings.HasPrefix(got, defaultSystemPrompt) || !strings.Contains(got, "USER RULES") || !strings.Contains(got, "PROJECT RULES") {
		t.Errorf("system prompt:\n%s", got)
	}
	if !strings.Contains(out.String(), "instructions: ") || !strings.Contains(out.String(), "AGENTS.md (1 lines)") {
		t.Errorf("report = %q", out.String())
	}
}

func TestSystemPromptWithoutInstructions(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root, err := tool.NewRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if got := systemPrompt(root, 0, &out); got != defaultSystemPrompt {
		t.Errorf("system prompt = %q", got)
	}
	if out.Len() != 0 {
		t.Errorf("report = %q, want nothing", out.String())
	}
}

func TestNewSessionReloadsSystemPrompt(t *testing.T) {
	root, err := tool.NewRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &agent.Agent{System: "old"}
	r := &repl{
		agent: a, root: root, recorder: &sessionRecorder{}, out: &bytes.Buffer{},
		loadSystem: func(io.Writer) string { return "new" },
	}
	if err := r.runCommand("/new"); err != nil {
		t.Fatal(err)
	}
	if a.System != "new" {
		t.Errorf("System = %q after /new, want it reloaded", a.System)
	}
}
