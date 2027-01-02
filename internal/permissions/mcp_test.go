package permissions

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func mcpCall(server string) Access { return Access{Op: OpMCP, Target: server, Detail: "{}"} }

func authorize(t *testing.T, e *Engine, tool string, a ...Access) Verdict {
	t.Helper()
	v, err := e.Authorize(context.Background(), tool, a)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A grant covers all of one server's tools, and no other server's.
func TestServerGrant(t *testing.T) {
	p := &scriptedPrompter{t: t, answers: []Answer{allowSession, deny, deny, deny}}
	e := NewEngine(dirWorkspace(ws), p)
	if err := e.UseGrantStore(context.Background(), &memGrantStore{}); err != nil {
		t.Fatal(err)
	}
	e.AllowServerGrants("cad")
	e.AllowServerGrants("other")
	if v := authorize(t, e, "mcp__cad__box", mcpCall("cad")); !v.Allowed || v.Basis != BasisUserSession {
		t.Errorf("first call: %+v", v)
	}
	// Remembering isn't offered, though there is a store.
	if got := p.prompts[0].Options; !reflect.DeepEqual(got, onceSessDeny) {
		t.Errorf("options = %v", got)
	}
	if v := authorize(t, e, "mcp__cad__save", mcpCall("cad")); !v.Allowed || v.Basis != BasisSessionGrant {
		t.Errorf("another tool: %+v", v)
	}
	if v := authorize(t, e, "mcp__other__box", mcpCall("other")); v.Allowed {
		t.Errorf("another server: %+v", v)
	}
	// It doesn't stretch to anything else the call might do.
	if v := authorize(t, e, "mcp__cad__box", mcpCall("cad"), write(outsideFile)); v.Allowed {
		t.Errorf("with a write outside: %+v", v)
	}
	if !e.EndServerGrant("cad") || e.EndServerGrant("cad") {
		t.Error("EndServerGrant should report whether there was a grant")
	}
	if v := authorize(t, e, "mcp__cad__box", mcpCall("cad")); v.Allowed {
		t.Errorf("after the grant ended: %+v", v)
	}
}

func TestServerCallsAreAskedAboutOtherwise(t *testing.T) {
	p := &scriptedPrompter{t: t, answers: []Answer{allowSession, deny, deny}}
	e := NewEngine(dirWorkspace(ws), p)
	// A saved grant, however it got there, doesn't count; nor does auto-approval.
	st := &memGrantStore{grants: []Grant{{Tool: ServerGrant("net"), Op: OpMCP}, {Tool: ServerGrant("cad"), Op: OpMCP}}}
	if err := e.UseGrantStore(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	e.AutoApproveWrites()
	e.AutoApproveExec("mcp__net__send")
	e.AllowServerGrants("cad")
	// A server with network access isn't allowed grants, so "session" counts as once.
	if v := authorize(t, e, "mcp__net__send", mcpCall("net")); v.Basis != BasisUserOnce {
		t.Errorf("networked: %+v", v)
	}
	if got := p.prompts[0].Options; !reflect.DeepEqual(got, onceOrDeny) {
		t.Errorf("options = %v", got)
	}
	if v := authorize(t, e, "mcp__net__send", mcpCall("net")); v.Allowed {
		t.Errorf("networked, again: %+v", v)
	}
	if v := authorize(t, e, "mcp__cad__box", mcpCall("cad")); v.Allowed {
		t.Errorf("with only a saved grant: %+v", v)
	}
	if v, _ := NewEngine(dirWorkspace(ws), nil).Authorize(context.Background(), "x", []Access{mcpCall("cad")}); v.Allowed {
		t.Error("allowed with nobody to ask")
	}
}

func TestServerPromptShowsExactlyWhatIsSent(t *testing.T) {
	a := mcpCall("cad")
	a.Detail = "tool box\n{\n  \"path\": \"a\u202eb\x1b[2J\"\n}"
	_, _, out, _ := ask(t, Prompt{Tool: "mcp__cad__box\x1b[2J", Accesses: []Access{a}, Options: onceSessDeny}, line{text: "a"})
	for _, want := range []string{"Allow mcp__cad__box\\x1b[2J to:", "mcp     cad\n", `    |   "path": "a\u202eb\x1b[2J"`, "a = allow all of cad's tools for this session"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.ContainsAny(out, "\x1b\u202e") {
		t.Errorf("unescaped: %q", out)
	}
}
