package permissions

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestProtectedReason(t *testing.T) {
	protected := []string{
		".git/hooks/pre-commit", ".git/config", ".git", "sub/.git/hooks/post-checkout", ".GIT/config",
		".vscode/tasks.json", ".idea/workspace.xml", ".devcontainer/devcontainer.json",
		".envrc", "sub/.envrc", ".gitmodules",
		"AGENTS.md", "sub/agents.md", ".github/workflows", ".github/workflows/ci.yml", "sub/.GitHub/Workflows/x.yml",
		".husky/pre-commit", "app.code-workspace", ".claude/settings.json",
	}
	for _, p := range protected {
		if ProtectedReason(p) == "" {
			t.Errorf("%s should be protected", p)
		}
	}
	for _, p := range []string{"main.go", ".gitignore", "docs/git/config", "envrc", ".github/README.md", "my.git/x",
		"workflows/ci.yml", "docs/workflows", "AGENTS.md/x", "agents.go", "code-workspace"} {
		if why := ProtectedReason(p); why != "" {
			t.Errorf("%s should not be protected (%s)", p, why)
		}
	}
}

func TestIsSecret(t *testing.T) {
	for _, p := range []string{
		".env", ".env.local", ".env.production", "api/.env", "server.key", "certs/tls.pem", "id_ed25519",
		".ssh/config", "deploy/.aws/credentials", ".npmrc", "store.p12", "ID_RSA",
		".envrc", "prod.env", "credentials.json", "deploy/terraform.tfvars", "x.auto.tfvars.json", "secrets.yaml", "k8s/secrets.yml",
	} {
		if !IsSecret(p) {
			t.Errorf("%s should be secret", p)
		}
	}
	for _, p := range []string{".env.example", ".env.sample", "env.go", "keys.go", "id_ed25519.pub", "pem/readme.md", ".environment",
		"example.env", "sample.env", "terraform.tfvars.example", "credentials.go", "secrets.go", "package.json"} {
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

// Neither a grant nor auto-approval covers a write that could make git run something: to the config of a
// repository by any name, or one that turns a directory into a repository.
func TestWritesToGitDirsByLayoutAsk(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"repo.git/objects", "repo.git/refs", "half/objects", "half/refs", "wt", "plain/refs", "objects"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"repo.git/HEAD", "wt/HEAD", "HEAD"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e := NewEngine(dirWorkspace(dir), nil) // nobody to ask, so asking means denying
	e.AutoApproveWrites()
	e.grants[Grant{Tool: "edit", Op: OpWrite}] = true
	for path, allowed := range map[string]bool{
		"repo.git/config": false, "repo.git/CONFIG": false, "repo.git/hooks/post-update": false, "repo.git/HEAD": false,
		"half/HEAD": false, "wt/commondir": false, "refs/x": false, // completes the layout, in the workspace itself for the last
		"repo.git/description": true, "repo.git/src/config": true, "half/config": true, "plain/HEAD": true, "config": true, "a.go": true,
	} {
		v, _ := e.Authorize(context.Background(), "edit", []Access{write(filepath.Join(dir, path))})
		if v.Allowed != allowed {
			t.Errorf("write to %s: allowed = %v, want %v", path, v.Allowed, allowed)
		}
	}
	if got := Note(dirWorkspace(dir), write(filepath.Join(dir, "repo.git/config"))); got != "protected: "+gitDirReason {
		t.Errorf("Note = %q", got)
	}
}

// The instructions are loaded through a symlink, so a write to what it points to counts as one to them.
func TestWriteToLinkedInstructionsAsks(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("notes.md", filepath.Join(dir, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(dirWorkspace(dir), nil) // nobody to ask, so asking means denying
	e.AutoApproveWrites()
	for path, allowed := range map[string]bool{"notes.md": false, "other.md": true} {
		if v, _ := e.Authorize(context.Background(), "edit", []Access{write(filepath.Join(dir, path))}); v.Allowed != allowed {
			t.Errorf("write to %s: allowed = %v, want %v", path, v.Allowed, allowed)
		}
	}
}
