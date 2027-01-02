// Package permissions decides whether a tool call may run. Tools describe what a call will touch as
// a list of Accesses; the engine evaluates those against the workspace and the user's grants.
package permissions

import (
	"context"
	"fmt"
)

// Op is the kind of operation an Access performs.
type Op int

const (
	OpRead    Op = iota // reads a file or directory
	OpWrite             // creates or modifies a file; implies read
	OpExec              // runs a command whose effects can't be described statically
	OpNetwork           // talks to the network
	// OpDelegate hands a task to a subagent. It touches nothing itself: every tool call the subagent
	// makes is authorized and audited on its own, so policy allows it without asking.
	OpDelegate
	// OpMCP calls a tool of an MCP server, a program the harness can't see into; Access.Target names the
	// server.
	OpMCP
)

func (o Op) String() string {
	switch o {
	case OpRead:
		return "read"
	case OpWrite:
		return "write"
	case OpExec:
		return "exec"
	case OpNetwork:
		return "network"
	case OpDelegate:
		return "delegate"
	case OpMCP:
		return "mcp"
	default:
		return fmt.Sprintf("op(%d)", int(o))
	}
}

// Access is one thing a tool call will touch.
// Path is absolute with symlinks resolved; it is empty for operations that don't act on a path.
// Target is what is acted on when that isn't a path: for OpMCP, the name of the server.
// Detail is what the user needs to see to judge the access beyond its path, e.g. the command an exec
// runs. Policy never looks at it.
// Preview shows what a write will change, for the prompt. Policy doesn't look at it either, and it isn't
// kept in the audit log, which has the call's whole input.
type Access struct {
	Op      Op
	Path    string
	Target  string
	Detail  string
	Preview string
}

func (a Access) String() string {
	if a.Target != "" {
		return a.Op.String() + " " + a.Target
	}
	if a.Path == "" {
		return a.Op.String()
	}
	return a.Op.String() + " " + a.Path
}

// ParseOp is the inverse of Op.String for the named operations.
func ParseOp(s string) (Op, bool) {
	for _, o := range []Op{OpRead, OpWrite, OpExec, OpNetwork, OpDelegate, OpMCP} {
		if o.String() == s {
			return o, true
		}
	}
	return 0, false
}

// agentKey is the context key for the label of the subagent making a tool call.
type agentKey struct{}

// WithAgent returns a context for authorizing the tool calls of the subagent with the given label, so a
// prompt can tell the user who is asking.
func WithAgent(ctx context.Context, label string) context.Context {
	return context.WithValue(ctx, agentKey{}, label)
}

// agentFrom returns the label set by WithAgent, or "" for the main agent.
func agentFrom(ctx context.Context) string {
	label, _ := ctx.Value(agentKey{}).(string)
	return label
}
