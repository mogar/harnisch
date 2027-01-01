# Permissions

The permission engine decides whether a tool call may run, protecting the workspace from unauthorized operations.

## Operations

| Operation | Description |
|-----------|-------------|
| `OpRead`  | Reads a file or directory |
| `OpWrite` | Creates or modifies a file; implies read |
| `OpExec`  | Runs a command (effects not statically describable) |
| `OpNetwork` | Talks to the network |

## Policy Rules

Every tool call describes its accesses as a list of `Access{Op, Path}` pairs. The engine evaluates each access against these rules:

1. **Read inside workspace** → auto-allowed
2. **Write inside workspace** → allowed with a session or saved grant, or if `AutoApproveWrites` is
   set; otherwise ask (once, session, or remember). Protected paths and likely secrets are always asked
   about, once only
3. **Command inside workspace** → allowed if `AutoApproveExec` is set for the tool and the call does
   nothing else, such as use the network; otherwise ask (once only). The caller must only set it for a
   tool whose sandbox has no network and hides secrets
4. **Anything else** → approval required (paths outside workspace, missing/relative paths, exec, network, unknown ops)
5. **No accesses specified** → approval required (engine can't evaluate the tool)

A call only succeeds if **all** its accesses are allowed.

## Grants

When a user approves a tool's write operation inside the workspace, the engine can remember this:

- `AllowOnce` → approval valid for this call only
- `AllowSession` → future writes inside the workspace by the same tool are allowed for the session
- `AllowRemember` → as session, and also saved through a `GrantStore` so later sessions in the same
  workspace start with it. Only offered when a `GrantStore` is set (`UseGrantStore`). If saving
  fails, the grant still applies for the session and the verdict carries a `Warning`.

Grants are `(tool, op)` pairs and only ever cover writes inside the workspace; anything else is
approved one call at a time. `Grants()` lists them and `Revoke(tool)` removes them (`""` for all).

## Verdicts and auditing

Every `Verdict` carries a `Basis` saying how it was reached (`policy`, `session_grant`,
`saved_grant`, `auto_approve`, `user_once`, `user_session`, `user_remember`, `user_deny`, `no_prompter`,
`prompt_failed`), plus the user's denial `Reason`. The agent writes these to the audit log; the
engine itself does no I/O apart from the `GrantStore`.

## User Prompts

The engine presents a structured prompt showing:
- Tool name
- List of accesses with their operation type and path
- Flag for accesses outside the workspace
- Available choices

### Interaction

- **y / yes** → allow once
- **a / always / session** → allow for session (if offered)
- **r / remember** → allow and remember for this workspace (if offered)
- **n / no** → deny (with optional reason for the model)

Non-terminal mode (no interactive stdin) denies all approvals automatically.

## Architecture

- `Engine` → main authorization logic with session state
- `Prompter` → interface for asking users (e.g., `TerminalPrompter`)
- `Workspace` → interface for checking if a path is inside the workspace
- `Verdict` → outcome with `Allowed`, an explanatory message, and its `Basis`
- `GrantStore` → optional persistence for remembered grants
