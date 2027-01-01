package permissions

import (
	"context"
	"testing"
)

func TestProtectedReason(t *testing.T) {
	protected := []string{
		".git/hooks/pre-commit", ".git/config", ".git", "sub/.git/hooks/post-checkout", ".GIT/config",
		".vscode/tasks.json", ".idea/workspace.xml", ".devcontainer/devcontainer.json",
		".envrc", "sub/.envrc", ".gitmodules",
	}
	for _, p := range protected {
		if ProtectedReason(p) == "" {
			t.Errorf("%s should be protected", p)
		}
	}
	for _, p := range []string{"main.go", ".gitignore", "docs/git/config", "envrc", ".github/README.md", "my.git/x"} {
		if why := ProtectedReason(p); why != "" {
			t.Errorf("%s should not be protected (%s)", p, why)
		}
	}
}

func TestIsSecret(t *testing.T) {
	for _, p := range []string{
		".env", ".env.local", ".env.production", "api/.env", "server.key", "certs/tls.pem", "id_ed25519",
		".ssh/config", "deploy/.aws/credentials", ".npmrc", "store.p12", "ID_RSA",
	} {
		if !IsSecret(p) {
			t.Errorf("%s should be secret", p)
		}
	}
	for _, p := range []string{".env.example", ".env.sample", "env.go", "keys.go", "id_ed25519.pub", "pem/readme.md", ".environment"} {
		if IsSecret(p) {
			t.Errorf("%s should not be secret", p)
		}
	}
}

func TestProtectedWriteIsNeverGranted(t *testing.T) {
	p := &scriptedPrompter{t: t, answers: []Answer{allowSession, allowOnce}}
	e := NewEngine(dirWorkspace(ws), p)
	ctx := context.Background()

	// A session grant for ordinary writes...
	if v, _ := e.Authorize(ctx, "edit", []Access{write(insideFile)}); !v.Allowed {
		t.Fatal("ordinary write denied")
	}
	// ...doesn't cover a protected path, which is asked about with no session option.
	hook := ws + "/.git/hooks/pre-commit"
	if v, _ := e.Authorize(ctx, "edit", []Access{write(hook)}); !v.Allowed || v.Basis != BasisUserOnce {
		t.Fatalf("protected write: %+v", v)
	}
	if len(p.prompts) != 2 {
		t.Fatalf("prompts = %d, want 2", len(p.prompts))
	}
	if got := p.prompts[1].Options; len(got) != 2 || got[0] != AllowOnce || got[1] != Deny {
		t.Errorf("protected write options = %v, want once or deny", got)
	}
}

func TestSecretReadAsks(t *testing.T) {
	p := &scriptedPrompter{t: t, answers: []Answer{deny}}
	e := NewEngine(dirWorkspace(ws), p)
	v, _ := e.Authorize(context.Background(), "read_file", []Access{read(ws + "/.env")})
	if v.Allowed {
		t.Fatal("secret read allowed without asking")
	}
	if len(p.prompts) != 1 || len(p.prompts[0].Options) != 2 {
		t.Errorf("prompts = %+v, want one once-or-deny prompt", p.prompts)
	}
	// Ordinary reads still need no prompt.
	if v, _ := e.Authorize(context.Background(), "read_file", []Access{read(insideFile)}); !v.Allowed {
		t.Error("ordinary read denied")
	}
}

func TestNote(t *testing.T) {
	w := dirWorkspace(ws)
	tests := []struct {
		a    Access
		want string
	}{
		{write(insideFile), ""},
		{read(outsideFile), "outside workspace"},
		{write(ws + "/.git/config"), "protected: git runs hooks and commands from its config"},
		{read(ws + "/.git/config"), ""},
		{read(ws + "/.env"), "may contain secrets"},
		{Access{Op: OpExec}, ""},
	}
	for _, tt := range tests {
		if got := Note(w, tt.a); got != tt.want {
			t.Errorf("Note(%v) = %q, want %q", tt.a, got, tt.want)
		}
	}
}

// Neither a grant, from this session or saved, nor auto-approval covers a write to a likely secret.
func TestSecretWriteAlwaysAsks(t *testing.T) {
	p := &scriptedPrompter{t: t, answers: []Answer{allowSession, allowOnce, {Choice: AllowSession}, deny}}
	e := NewEngine(dirWorkspace(ws), p)
	ctx := context.Background()
	secret := []Access{write(ws + "/.env")}

	if v, _ := e.Authorize(ctx, "edit", []Access{write(insideFile)}); !v.Allowed {
		t.Fatal("ordinary write denied")
	}
	e.AutoApproveWrites()
	if v, _ := e.Authorize(ctx, "edit", secret); !v.Allowed || v.Basis != BasisUserOnce {
		t.Errorf("with a grant: %+v", v)
	}
	// A session answer isn't offered, so it counts as once and the next write asks again.
	if v, _ := e.Authorize(ctx, "other", secret); v.Basis != BasisUserOnce {
		t.Errorf("session answer: %+v", v)
	}
	if v, _ := e.Authorize(ctx, "other", secret); v.Allowed {
		t.Errorf("after a session answer: %+v", v)
	}
	if len(p.prompts) != 4 {
		t.Fatalf("prompts = %d, want 4", len(p.prompts))
	}
	for _, pr := range p.prompts[1:] {
		if len(pr.Options) != 2 || pr.Options[0] != AllowOnce || pr.Options[1] != Deny {
			t.Errorf("options = %v, want once or deny", pr.Options)
		}
	}

	saved := NewEngine(dirWorkspace(ws), nil) // nobody to ask, so asking means denying
	saved.grants[Grant{Tool: "edit", Op: OpWrite}] = true
	if v, _ := saved.Authorize(ctx, "edit", secret); v.Allowed {
		t.Error("a saved grant covered a secret")
	}
}
