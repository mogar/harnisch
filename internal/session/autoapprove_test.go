package session

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/permissions"
)

// With auto-approval, files are edited and commands run without a prompt and can't read secrets, until one creates a path
// that could run code outside the sandbox. Every decision is audited.
func TestAutoApprove(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	sc, srv := newScripted(t,
		calls("create_file", map[string]any{"path": "made.txt", "contents": "x"}),
		calls("bash", map[string]any{"command": "echo ran; cat .env"}),
		calls("bash", map[string]any{"command": "mkdir -p sub/.git/hooks"}),
		calls("bash", map[string]any{"command": "touch third"}),
		calls("create_file", map[string]any{"path": "late.txt", "contents": "x"}),
		done("ok"))
	cfg, ws := setup(t, srv)
	cfg.Bash.Enabled, cfg.AutoApprove = true, true
	if err := os.WriteFile(filepath.Join(ws, ".env"), []byte("TOKEN=hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st := openStore(t)
	prompts := &promptRecorder{}
	var warnings []string
	s := start(t, Options{Config: cfg, Workspace: ws, Store: st, Prompter: prompts.factory, Events: func(e agent.Event) {
		if e.Kind == agent.EventWarning {
			warnings = append(warnings, e.Text)
		}
	}})
	if why := s.Info().Bash.Unavailable; why != "" {
		t.Skipf("sandbox unavailable: %s", why)
	}
	if !s.Info().Bash.AutoApprove {
		t.Fatalf("bash = %+v", s.Info().Bash)
	}
	if err := s.Send(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(ws, "made.txt")); err != nil {
		t.Error(err)
	}
	first := sc.request(2).toolMessages()
	if len(first) != 2 || !strings.Contains(first[1], "ran\n") || strings.Contains(first[1], "hunter2") {
		t.Errorf("first command's result = %q", first)
	}
	// The model is told as soon as commands are asked about again, within the same turn.
	for i, unasked := range []bool{true, true, true, false, false} {
		for _, tl := range sc.request(i).Tools {
			if tl.Function.Name == "bash" && strings.Contains(tl.Function.Description, "without asking") != unasked {
				t.Errorf("request %d: want unasked = %v in the description:\n%s", i, unasked, tl.Function.Description)
			}
		}
	}
	// Only what came after the command that made a .git directory was asked about.
	if len(prompts.prompts) != 2 || prompts.prompts[0].Accesses[0].Detail != "touch third" ||
		prompts.prompts[1].Tool != "create_file" {
		t.Errorf("prompts = %+v", prompts.prompts)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "sub/.git") || !strings.Contains(warnings[0], "asked about") {
		t.Errorf("warnings = %q", warnings)
	}

	audit, err := st.Audit(context.Background(), s.Info().Workspace, 10)
	if err != nil {
		t.Fatal(err)
	}
	auto := 0
	for _, e := range audit {
		if e.Basis == string(permissions.BasisAutoApprove) && e.Allowed {
			auto++
		}
	}
	if len(audit) != 5 || auto != 3 {
		t.Errorf("audit = %+v, want 5 entries, 3 of them auto-approved", audit)
	}
}

func TestAutoApproveOfCommandsNeedsNoNetwork(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	_, srv := newScripted(t, calls("bash", map[string]any{"command": "touch made"}), done("ok"))
	cfg, ws := setup(t, srv)
	cfg.Bash.Enabled, cfg.AutoApprove, cfg.Bash.Network = true, true, true
	s := start(t, Options{Config: cfg, Workspace: ws}) // nobody to ask, so asking means denying
	if s.Info().Bash.AutoApprove {
		t.Error("commands with network access are auto-approved")
	}
	if !slices.ContainsFunc(s.Info().Warnings, func(w string) bool { return strings.Contains(w, "auto_approve") }) {
		t.Errorf("the user wasn't told: %q", s.Info().Warnings)
	}
	if err := s.Send(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws, "made")); err == nil {
		t.Error("the command ran without approval")
	}
}

// Edits don't depend on the sandbox, so they are covered with bash off too.
func TestAutoApproveEditsWithoutBash(t *testing.T) {
	_, srv := newScripted(t,
		calls("create_file", map[string]any{"path": "made.txt", "contents": "x"}),
		calls("create_file", map[string]any{"path": ".env", "contents": "x"}),
		done("ok"))
	cfg, ws := setup(t, srv)
	cfg.AutoApprove = true
	s := start(t, Options{Config: cfg, Workspace: ws}) // nobody to ask, so asking means denying
	if info := s.Info(); !info.AutoApprove || info.Bash.AutoApprove {
		t.Errorf("info = %+v", info)
	}
	if err := s.Send(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ws, "made.txt")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(ws, ".env")); err == nil {
		t.Error(".env was written without approval")
	}
}
