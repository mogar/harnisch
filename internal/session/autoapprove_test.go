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

// With auto-approval, commands run without a prompt and can't read secrets, until one creates a path
// that could run code outside the sandbox. Every decision is audited.
func TestBashAutoApprove(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	sc, srv := newScripted(t,
		calls("bash", map[string]any{"command": "echo ran; cat .env"}),
		calls("bash", map[string]any{"command": "mkdir -p sub/.git/hooks"}),
		calls("bash", map[string]any{"command": "touch third"}),
		done("ok"))
	cfg, ws := setup(t, srv)
	cfg.Bash.Enabled, cfg.Bash.AutoApprove = true, true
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

	first := sc.request(1).toolMessages()
	if len(first) != 1 || !strings.Contains(first[0], "ran\n") || strings.Contains(first[0], "hunter2") {
		t.Errorf("first command's result = %q", first)
	}
	// Only the command after the one that made a .git directory was asked about.
	if len(prompts.prompts) != 1 || prompts.prompts[0].Accesses[0].Detail != "touch third" {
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
	if len(audit) != 3 || auto != 2 {
		t.Errorf("audit = %+v, want 3 entries, 2 of them auto-approved", audit)
	}
}

func TestBashAutoApproveNeedsNoNetwork(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	_, srv := newScripted(t, calls("bash", map[string]any{"command": "touch made"}), done("ok"))
	cfg, ws := setup(t, srv)
	cfg.Bash.Enabled, cfg.Bash.AutoApprove, cfg.Bash.Network = true, true, true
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
