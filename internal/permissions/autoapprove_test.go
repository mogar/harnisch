package permissions

import (
	"context"
	"testing"
)

func TestAutoApproveExec(t *testing.T) {
	ctx := context.Background()
	command := Access{Op: OpExec, Path: ws, Detail: "make"}
	e := NewEngine(dirWorkspace(ws), nil) // nobody to ask, so asking means denying

	if v, _ := e.Authorize(ctx, "bash", []Access{command}); v.Allowed {
		t.Error("a command was allowed by default")
	}
	e.AutoApproveExec("bash")
	if v, _ := e.Authorize(ctx, "bash", []Access{command}); !v.Allowed || v.Basis != BasisAutoApprove {
		t.Errorf("verdict = %+v", v)
	}
	for name, c := range map[string]struct {
		tool     string
		accesses []Access
	}{
		"another tool":        {"other", []Access{command}},
		"no accesses":         {"bash", nil},
		"no path":             {"bash", []Access{{Op: OpExec}}},
		"outside":             {"bash", []Access{{Op: OpExec, Path: "/etc"}}},
		"with network":        {"bash", []Access{command, {Op: OpNetwork}}},
		"with a write":        {"bash", []Access{command, write(insideFile)}},
		"with a secret read":  {"bash", []Access{command, read(ws + "/.env")}},
		"only a write inside": {"bash", []Access{write(insideFile)}},
	} {
		if v, _ := e.Authorize(ctx, c.tool, c.accesses); v.Allowed {
			t.Errorf("%s: allowed", name)
		}
	}
	if len(e.Grants()) != 0 {
		t.Errorf("grants = %v", e.Grants())
	}

	if !e.StopAutoApprove() || e.StopAutoApprove() {
		t.Error("StopAutoApprove should report only the first stop")
	}
	if v, _ := e.Authorize(ctx, "bash", []Access{command}); v.Allowed {
		t.Error("still allowed after stopping")
	}
}

// The prompt for a command that also uses the network must show the command.
func TestAutoApproveExecPromptShowsCommand(t *testing.T) {
	p := &scriptedPrompter{t: t, answers: []Answer{deny}}
	e := NewEngine(dirWorkspace(ws), p)
	e.AutoApproveExec("bash")
	e.Authorize(context.Background(), "bash", []Access{{Op: OpExec, Path: ws, Detail: "curl x"}, {Op: OpNetwork}})
	if len(p.prompts) != 1 || len(p.prompts[0].Accesses) != 2 || p.prompts[0].Accesses[0].Detail != "curl x" {
		t.Errorf("prompts = %+v", p.prompts)
	}
}

func TestAutoApproveWrites(t *testing.T) {
	ctx := context.Background()
	e := NewEngine(dirWorkspace(ws), nil) // nobody to ask, so asking means denying
	e.AutoApproveWrites()
	for _, tool := range []string{"create_file", "find_replace_in_file"} {
		if v, _ := e.Authorize(ctx, tool, []Access{write(insideFile)}); !v.Allowed || v.Basis != BasisAutoApprove {
			t.Errorf("%s: verdict = %+v", tool, v)
		}
	}
	if v, _ := e.Authorize(ctx, "read_file", []Access{read(insideFile)}); v.Basis != BasisPolicy {
		t.Errorf("read: verdict = %+v", v)
	}
	for name, a := range map[string]Access{
		"protected":   write(ws + "/sub/.git/hooks/pre-commit"),
		"secret":      write(ws + "/.env"),
		"secret read": read(ws + "/.env"),
		"outside":     write(outsideFile),
		"sibling":     write(siblingPrefix),
		"relative":    write("a.go"),
		"command":     {Op: OpExec, Path: ws},
		"network":     {Op: OpNetwork},
	} {
		// Together with a write that is covered, too: every access must be allowed.
		for _, accesses := range [][]Access{{a}, {write(insideFile), a}} {
			if v, _ := e.Authorize(ctx, "edit", accesses); v.Allowed {
				t.Errorf("%s: allowed %v", name, accesses)
			}
		}
	}
	if !e.StopAutoApprove() {
		t.Error("StopAutoApprove said it wasn't on")
	}
	if v, _ := e.Authorize(ctx, "create_file", []Access{write(insideFile)}); v.Allowed {
		t.Error("still allowed after stopping")
	}
}
