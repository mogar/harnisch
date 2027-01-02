package permissions

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Policy, evaluated per access; a call runs only if every access is allowed:
//
//	read inside the workspace   → allow, unless the file is likely to hold secrets (see IsSecret)
//	delegate to a subagent      → allow; the subagent's own calls are each checked against this policy
//	write inside the workspace  → allow with AutoApproveWrites, or a session or saved grant for the tool;
//	                              otherwise ask (once, session, or remember for this workspace when a
//	                              GrantStore is set). Protected paths (see writeProtected) and likely
//	                              secrets are never covered by any of these
//	command in the workspace    → allow if the tool has AutoApproveExec and the call does nothing else,
//	                              such as use the network; otherwise ask (once only)
//	call an MCP server's tool   → allow with a session grant for the server, which is only offered if the
//	                              server has no network access (see AllowServerGrants); otherwise ask
//	                              (once only). Never covered by auto-approval or a saved grant
//	anything else               → ask (once only); this covers secrets, protected writes, paths
//	                              outside the workspace, missing or relative paths, exec, network, and
//	                              unknown ops
//
// A call that reports no accesses is also asked about, since the engine can't tell what it does.

// Workspace reports whether an absolute, symlink-resolved path lies inside the workspace, whose
// absolute, symlink-resolved root is Dir.
type Workspace interface {
	Contains(path string) bool
	Dir() string
}

// Choice is the user's answer to a permission prompt. The zero value denies.
type Choice int

const (
	Deny Choice = iota
	AllowOnce
	AllowSession
	AllowRemember // a session grant that is also saved for future sessions in this workspace
)

func (c Choice) String() string {
	switch c {
	case Deny:
		return "deny"
	case AllowOnce:
		return "allow once"
	case AllowSession:
		return "allow for session"
	case AllowRemember:
		return "remember for this workspace"
	default:
		return fmt.Sprintf("choice(%d)", int(c))
	}
}

// Prompt asks the user to approve the accesses of one tool call that policy didn't already allow.
// Options lists the choices the user may pick from, in display order. Agent is the label of the subagent
// making the call (see WithAgent), or "" for the main agent; the model wrote it, so escape it to show it.
type Prompt struct {
	Tool     string
	Agent    string
	Accesses []Access
	Options  []Choice
}

// Answer is the user's response. Reason is optional feedback passed back to the model on denial.
type Answer struct {
	Choice Choice
	Reason string
}

// Prompter asks the user to approve a tool call. It should return promptly with an error once ctx is
// cancelled.
type Prompter interface {
	Ask(ctx context.Context, p Prompt) (Answer, error)
}

// Basis records how a verdict was reached, for the audit log.
type Basis string

const (
	BasisPolicy       Basis = "policy"        // every access is a read inside the workspace
	BasisSessionGrant Basis = "session_grant" // covered by a grant made earlier this session
	BasisSavedGrant   Basis = "saved_grant"   // covered by a grant saved in an earlier session
	BasisAutoApprove  Basis = "auto_approve"  // a write or command the user's settings allow without asking
	BasisUserOnce     Basis = "user_once"
	BasisUserSession  Basis = "user_session"
	BasisUserRemember Basis = "user_remember"
	BasisUserDeny     Basis = "user_deny"
	BasisNoPrompter   Basis = "no_prompter"   // approval was needed but nobody could be asked
	BasisPromptFailed Basis = "prompt_failed" // the prompt was interrupted or failed
)

// Verdict is the outcome of an authorization. When Allowed is false, Message explains why, worded for
// the model. Reason is the user's own reason for a denial, if they gave one. Warning, when set, is
// something the user should be told (e.g. a grant couldn't be saved).
type Verdict struct {
	Allowed bool
	Message string
	Basis   Basis
	Reason  string
	Warning string
}

// Grant is a standing approval for one tool to perform one kind of access inside the workspace.
// Reads inside the workspace need no grant, and apart from writes only calls to an MCP server can be
// granted beyond a single call. Such a grant covers all the server's tools, for this session only; Tool is
// then ServerGrant of its name.
type Grant struct {
	Tool string
	Op   Op
}

// ServerGrant returns the Grant.Tool of a grant for an MCP server. No tool's name has a colon.
func ServerGrant(server string) string { return "mcp:" + server }

// GrantInfo describes a grant held by the engine.
type GrantInfo struct {
	Grant
	Saved bool // saved for future sessions, not just this one
}

// GrantStore keeps grants across sessions. Implementations are scoped to one workspace.
type GrantStore interface {
	Grants(ctx context.Context) ([]Grant, error)
	SaveGrant(ctx context.Context, g Grant) error
	// RevokeGrants deletes the saved grants of tool, or all of them when tool is "", and reports how
	// many were deleted.
	RevokeGrants(ctx context.Context, tool string) (int, error)
}

// Engine authorizes tool calls against the policy above and remembers session grants.
// It is safe for concurrent use.
type Engine struct {
	workspace Workspace
	prompter  Prompter // nil denies anything that needs approval

	store GrantStore // nil offers no remember option

	mu        sync.Mutex
	grants    map[Grant]bool  // value: saved in the store
	autoWrite bool            // see AutoApproveWrites
	autoExec  map[string]bool // tools whose commands run without asking; see AutoApproveExec
	servers   map[string]bool // MCP servers that can be granted; see AllowServerGrants
}

func NewEngine(ws Workspace, p Prompter) *Engine {
	return &Engine{
		workspace: ws,
		prompter:  p,
		grants:    make(map[Grant]bool),
		autoExec:  make(map[string]bool),
		servers:   make(map[string]bool),
	}
}

// UseGrantStore loads the workspace's saved grants and saves future "remember" answers to gs.
func (e *Engine) UseGrantStore(ctx context.Context, gs GrantStore) error {
	saved, err := gs.Grants(ctx)
	if err != nil {
		return fmt.Errorf("loading saved grants: %w", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.store = gs
	for _, g := range saved {
		if g.Op == OpMCP {
			continue // never saved by this build: each session must ask again
		}
		e.grants[g] = true
	}
	return nil
}

// AutoApproveWrites lets every tool write inside the workspace without asking, except to protected paths
// and likely secrets. Like AutoApproveExec it is a setting rather than a grant: it isn't saved, listed or
// revoked as one.
func (e *Engine) AutoApproveWrites() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.autoWrite = true
}

// AutoApproveExec lets tool run commands in the workspace without asking. Nothing here checks what a
// command does, so the caller must make sure the tool confines them: a sandbox with no network and
// no sight of secrets.
func (e *Engine) AutoApproveExec(tool string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.autoExec[tool] = true
}

// AutoApprovesExec reports whether tool's commands run without asking now; see AutoApproveExec.
func (e *Engine) AutoApprovesExec(tool string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.autoExec[tool]
}

// AllowServerGrants lets the user grant all calls to an MCP server for the session. The caller must make sure
// that the server has no network access: under a grant the user doesn't see what the model sends it.
func (e *Engine) AllowServerGrants(server string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.servers[server] = true
}

// EndServerGrant drops the grant for an MCP server, so its calls are asked about again, and reports whether
// there was one.
func (e *Engine) EndServerGrant(server string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	g := Grant{Tool: ServerGrant(server), Op: OpMCP}
	_, had := e.grants[g]
	delete(e.grants, g)
	return had
}

// EndSessionGrants drops the grants given for the session, keeping the saved ones, and returns those it
// dropped, sorted by tool.
func (e *Engine) EndSessionGrants() []Grant {
	var ended []Grant
	for _, g := range e.Grants() {
		if !g.Saved {
			ended = append(ended, g.Grant)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, g := range ended {
		delete(e.grants, g)
	}
	return ended
}

// StopAutoApprove undoes AutoApproveWrites and AutoApproveExec, so what they allowed is asked about
// again; grants still hold. It reports whether either was in effect.
func (e *Engine) StopAutoApprove() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	was := e.autoWrite || len(e.autoExec) > 0
	e.autoWrite = false
	clear(e.autoExec)
	return was
}

// Grants lists the grants in effect, sorted by tool.
func (e *Engine) Grants() []GrantInfo {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]GrantInfo, 0, len(e.grants))
	for g, saved := range e.grants {
		out = append(out, GrantInfo{Grant: g, Saved: saved})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tool != out[j].Tool {
			return out[i].Tool < out[j].Tool
		}
		return out[i].Op < out[j].Op
	})
	return out
}

// Revoke removes tool's grants, both session and saved, or every grant when tool is "". It reports
// how many grants were removed. Session grants are dropped even if deleting the saved ones fails.
func (e *Engine) Revoke(ctx context.Context, tool string) (int, error) {
	e.mu.Lock()
	n := 0
	for g := range e.grants {
		if tool == "" || g.Tool == tool {
			delete(e.grants, g)
			n++
		}
	}
	gs := e.store
	e.mu.Unlock()
	if gs == nil {
		return n, nil
	}
	if _, err := gs.RevokeGrants(ctx, tool); err != nil {
		return n, fmt.Errorf("deleting saved grants: %w", err)
	}
	return n, nil
}

// Authorize decides whether a call of the named tool with the given accesses may run, prompting the
// user when policy requires it. A non-nil error means the prompt itself failed (e.g. ctx was
// cancelled); the verdict is then always a denial.
func (e *Engine) Authorize(ctx context.Context, tool string, accesses []Access) (Verdict, error) {
	pending, sessionable, basis := e.pending(tool, accesses)
	if len(accesses) > 0 && len(pending) == 0 {
		return Verdict{Allowed: true, Basis: basis}, nil
	}
	if len(accesses) == 0 {
		sessionable = false
	}

	if e.prompter == nil {
		v := denied(tool, pending, "no way to ask the user for approval")
		v.Basis = BasisNoPrompter
		return v, nil
	}

	e.mu.Lock()
	gs := e.store
	e.mu.Unlock()
	options := []Choice{AllowOnce}
	if sessionable {
		options = append(options, AllowSession)
		if gs != nil && !slices.ContainsFunc(pending, func(a Access) bool { return a.Op == OpMCP }) {
			options = append(options, AllowRemember)
		}
	}
	options = append(options, Deny)

	answer, err := e.prompter.Ask(ctx, Prompt{Tool: tool, Agent: agentFrom(ctx), Accesses: pending, Options: options})
	if err != nil {
		v := denied(tool, pending, "the approval prompt failed")
		v.Basis = BasisPromptFailed
		return v, err
	}

	// The prompter may only pick what was offered; an unoffered grant counts as allow once.
	choice := answer.Choice
	if (choice == AllowSession || choice == AllowRemember) && !offered(options, choice) {
		choice = AllowOnce
	}

	switch choice {
	case AllowSession, AllowRemember:
		v := Verdict{Allowed: true, Basis: BasisUserSession}
		saved := false
		if choice == AllowRemember {
			v.Basis = BasisUserRemember
			saved = true
			for _, g := range grantsFor(tool, pending) {
				if err := gs.SaveGrant(context.WithoutCancel(ctx), g); err != nil {
					saved = false
					v.Warning = fmt.Sprintf("could not save the grant for %s (%v); it applies to this session only", tool, err)
					break
				}
			}
		}
		e.mu.Lock()
		for _, g := range grantsFor(tool, pending) {
			e.grants[g] = e.grants[g] || saved
		}
		e.mu.Unlock()
		return v, nil
	case AllowOnce:
		return Verdict{Allowed: true, Basis: BasisUserOnce}, nil
	default:
		v := denied(tool, pending, answer.Reason)
		v.Basis = BasisUserDeny
		v.Reason = answer.Reason
		return v, nil
	}
}

// pending returns the accesses that need the user's approval, whether all of them are eligible for a
// grant, and, for accesses that need no approval, the strongest basis that allowed them.
func (e *Engine) pending(tool string, accesses []Access) (pending []Access, sessionable bool, basis Basis) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.autoExec[tool] && onlyExecInside(e.workspace, accesses) {
		return nil, false, BasisAutoApprove
	}
	sessionable = true
	basis = BasisPolicy
	for _, a := range accesses {
		rel, inside := relTo(e.workspace, a.Path)
		switch {
		case a.Op == OpRead && inside && !IsSecret(rel):
			continue
		case a.Op == OpDelegate && a.Path == "":
			continue
		case a.Op == OpWrite && inside && writeProtected(e.workspace, rel) == "" && !IsSecret(rel):
			if saved, ok := e.grants[Grant{Tool: tool, Op: OpWrite}]; ok {
				if saved {
					basis = BasisSavedGrant
				} else if basis == BasisPolicy {
					basis = BasisSessionGrant
				}
				continue
			}
			if e.autoWrite {
				if basis == BasisPolicy {
					basis = BasisAutoApprove
				}
				continue
			}
		case a.Op == OpMCP && a.Path == "" && a.Target != "" && e.servers[a.Target]:
			if _, ok := e.grants[Grant{Tool: ServerGrant(a.Target), Op: OpMCP}]; ok {
				if basis != BasisSavedGrant {
					basis = BasisSessionGrant
				}
				continue
			}
		default:
			sessionable = false
		}
		pending = append(pending, a)
	}
	return pending, sessionable, basis
}

// onlyExecInside reports whether all a call does is run commands inside the workspace. A call that does
// more is asked about as a whole, so that the prompt shows the command and not just the rest.
func onlyExecInside(ws Workspace, accesses []Access) bool {
	for _, a := range accesses {
		if _, inside := relTo(ws, a.Path); a.Op != OpExec || !inside {
			return false
		}
	}
	return len(accesses) > 0
}

// grantsFor returns the distinct grants that cover accesses.
func grantsFor(tool string, accesses []Access) []Grant {
	var out []Grant
	for _, a := range accesses {
		g := Grant{Tool: tool, Op: a.Op}
		if a.Op == OpMCP {
			g.Tool = ServerGrant(a.Target)
		}
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	return out
}

func offered(options []Choice, c Choice) bool {
	for _, o := range options {
		if o == c {
			return true
		}
	}
	return false
}

func denied(tool string, accesses []Access, reason string) Verdict {
	var b strings.Builder
	fmt.Fprintf(&b, "permission denied for %s", tool)
	if len(accesses) > 0 {
		parts := make([]string, len(accesses))
		for i, a := range accesses {
			parts[i] = a.String()
		}
		fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
	}
	if reason != "" {
		fmt.Fprintf(&b, ": %s", reason)
	}
	b.WriteString(". Do not retry the same call; adjust your approach or ask the user.")
	return Verdict{Message: b.String()}
}
