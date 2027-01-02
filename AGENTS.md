# AGENTS.md

Harnisch is an LLM agent harness in Go whose priority is safety: tools are permission-checked, shell
commands are sandboxed, and sessions and permission decisions are logged append-only. README.md
describes how it behaves for users; read the section for the area you're changing.

## Build and check

```sh
gofmt -w harnisch internal   # before finishing; never format vendor/
go vet ./...
go test ./...                # no Ollama server or API key needed
go build -o bin/agent ./harnisch/agent
```

- Needs cgo and gcc (SQLite). bubblewrap (`bwrap`) is needed for the sandbox tests.
- Dependencies are vendored. After changing go.mod, run `go mod tidy && go mod vendor`; don't edit
  `vendor/` by hand.

## Layout

- `harnisch/agent/`: the terminal frontend. Flags, the startup banner and the input loop are in
  `main.go`, the event renderer in `render.go`. Slash commands are entries in the table in
  `commands.go`; add a command there and nowhere else. It only shows things: anything another frontend
  would also need belongs in `internal/session`.
- `internal/session/`: one live conversation. `session.New` builds the provider, tools, sandbox,
  permission engine and instructions from the settings and connects them to the store; frontends call
  its methods (`Send`, `Compact`, `Reset`, ...) and get progress as events and startup state as `Info`.
  `subagent.go` is the subagent tool: a second `agent.Agent` sharing the session's provider and
  permission engine, with its own forked `tool.Root` and a child session in the store.
- `internal/agent/`: the loop, context accounting, trimming and compaction. It never writes to the
  terminal: it reports what happens as `Event`s (`events.go`), with text as produced, and each frontend
  renders them. The terminal's renderer is `harnisch/agent/render.go`.
- `internal/tool/`: tools, one to a file (`read.go`, `list.go`, `edit.go`, `create.go`, `grep.go`, `bash.go`).
  `root.go` holds `Root`, the workspace the tools share; `seen.go` is the part of it that tracks what the
  model has read; `files.go` reads and writes whole files for them.
- `internal/permissions/`: the policy engine, plus protected and secret paths (`sensitive.go`).
- `internal/sandbox/`: the bubblewrap command line, for commands (`sandbox.go`) and for MCP servers
  (`server.go`).
- `internal/mcp/`: the client for MCP servers; only it may import the MCP SDK. It bounds and checks what a
  server sends. `internal/session/mcp.go` decides which servers run and what the model gets of them, and holds
  the review. `mcptest/` is a server for tests that can misbehave.
- `internal/provider/`: the provider interface, with `ollama/`, `openai/` (any server with an
  OpenAI-compatible API, such as Loom) and `anthropic/` behind it. Only `provider/anthropic` may import
  the Anthropic SDK.
- `internal/paths/`, `internal/text/` and `internal/safefile/`: whether a path lies inside a directory,
  cutting text at a character boundary, and reading a file from the workspace, which may turn out to be a
  pipe or huge. Use these rather than writing any of them again, or `os.ReadFile` on a workspace file.
- `internal/store/`: SQLite sessions, usage, audit log and grants.
- `internal/config/`: the user's settings file. A new setting goes in its struct (with a `comment`
  tag, which `-show-config` prints), in `Default`, in `Validate` if it can be wrong, and, if it has a
  flag, in `harnisch/agent/settings.go`.
- `internal/tuning/`: every context-window threshold. Put new ones here, documented the same way.

## Rules that keep it safe

Breaking any of these is a security bug, even if every test passes.

- A tool resolves its paths in `Prepare` and reports them as `Accesses`. `Run` may touch only those.
  The one exception is the subagent tool, whose `Run` touches nothing itself: each call its agent
  makes goes through the same engine and audit log. A subagent never gets a tool the main agent lacks.
- The permission decision is written to the audit log before the tool runs; if the write fails, the
  tool doesn't run.
- Anything sandboxed is started through `bwrapCommand` in `internal/sandbox`, which keeps the harness's
  environment, and so its API keys, from it.
- Commands never run outside the sandbox. If bubblewrap doesn't work, the bash tool is disabled.
- MCP servers never run outside the sandbox, and a start is in the audit log before it happens. Nothing a
  server says about itself reaches the model until the user has approved exactly that text. Its claims about
  a tool, such as `readOnlyHint`, decide nothing.
- A grant for an MCP server is only for the session, and only if the server has no network access.
- Commands skip the prompt only if the user turned on `auto_approve`, and then only in a sandbox with no
  network and `HideSecrets` set. Edits it allows never include protected paths or likely secrets.
- Text from the model, files or tools passes through `termsafe` before it reaches the terminal:
  `Text` for prose, `Strict` for anything the user must judge exactly, such as tool names, paths and
  commands.
- Messages and the audit log are append-only, which the schema enforces. Record a change of state as a
  new message, as compaction does. Never edit a shipped migration; add a new one.
- Settings come only from the user's config file and flags, never from the workspace.
- Anything sent to the provider without asking, such as AGENTS.md, must pass the checks a read would:
  inside the workspace after resolving symlinks, and not a likely secret.

## Style

- Doc comments are full sentences that explain why, not just what.
- New behaviour comes with tests, including the refusal and edge cases. The tests use real temporary
  directories (see `newWorkspace` in `internal/tool/fs_test.go`) and recorded provider streams.
- When behaviour visible to users changes, update README.md in the same change.
- Errors and messages meant for the model say what to do next, such as "read it again first".
