package permissions

import (
	"context"
	"strings"
	"testing"
)

// Starting a subagent touches nothing itself, so policy allows it without asking: each of the
// subagent's own calls is checked.
func TestDelegateNeedsNoApproval(t *testing.T) {
	e := NewEngine(dirWorkspace(ws), nil)
	delegate := Access{Op: OpDelegate, Detail: "explore: find the config loader"}
	v, err := e.Authorize(context.Background(), "subagent", []Access{delegate})
	if err != nil || !v.Allowed || v.Basis != BasisPolicy {
		t.Errorf("delegate: verdict %+v, err %v", v, err)
	}

	// Nothing else rides along with it: a write in the same call still needs approval.
	p := &scriptedPrompter{t: t, answers: []Answer{deny}}
	e = NewEngine(dirWorkspace(ws), p)
	if v, _ := e.Authorize(context.Background(), "subagent", []Access{delegate, write(insideFile)}); v.Allowed {
		t.Error("a write beside a delegate was allowed unasked")
	}
	if len(p.prompts) != 1 || len(p.prompts[0].Accesses) != 1 || p.prompts[0].Accesses[0].Op != OpWrite {
		t.Errorf("prompts = %+v, want one for the write alone", p.prompts)
	}

	// A delegate that names a path isn't one this engine knows, so it is asked about.
	p = &scriptedPrompter{t: t, answers: []Answer{deny}}
	e = NewEngine(dirWorkspace(ws), p)
	if v, _ := e.Authorize(context.Background(), "subagent", []Access{{Op: OpDelegate, Path: insideFile}}); v.Allowed {
		t.Error("a delegate with a path was allowed unasked")
	}
}

func TestPromptNamesTheSubagent(t *testing.T) {
	p := &scriptedPrompter{t: t, answers: []Answer{deny, deny}}
	e := NewEngine(dirWorkspace(ws), p)
	e.Authorize(context.Background(), "create_file", []Access{write(insideFile)})
	e.Authorize(WithAgent(context.Background(), "fix the tests"), "create_file", []Access{write(insideFile)})
	if len(p.prompts) != 2 || p.prompts[0].Agent != "" || p.prompts[1].Agent != "fix the tests" {
		t.Errorf("prompts = %+v", p.prompts)
	}
}

// The label is the model's, so it is escaped like anything else the user must judge.
func TestTerminalPrompterShowsTheSubagentSafely(t *testing.T) {
	pr := Prompt{Tool: "create_file", Agent: "fix\x1b[2K tests", Accesses: []Access{write(insideFile)}, Options: onceOrDeny}
	_, _, out, _ := ask(t, pr, line{text: "n"})
	if strings.Contains(out, "\x1b") {
		t.Errorf("escape sequence reached the terminal:\n%q", out)
	}
	if !strings.Contains(out, `Allow create_file, for subagent "fix\x1b[2K tests", to:`) {
		t.Errorf("output:\n%s", out)
	}
}

func TestParseOpDelegate(t *testing.T) {
	if op, ok := ParseOp(OpDelegate.String()); !ok || op != OpDelegate {
		t.Errorf("ParseOp(%q) = %v, %v", OpDelegate.String(), op, ok)
	}
}
