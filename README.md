# Harnisch - A safe LLM harness

## TODO

* multi-line support in input
* on maxTurns expiration, request to continue instead of stopping
* on successful edit, provide only a snippet around the change instead of the whole file
* print bash output in real time

## Future Features

* dealing with long context (running out of prompt space)
* read only git tools (status, diff, log)
* plan vs steps view
* token limits

## Build and run

```sh
go mod tidy
go vet ./...         # static checks; run this constantly
go test ./...        # replay tests, no Ollama server needed
go build -o bin/agent ./harnisch/agent

./bin/agent -model qwen3.8:27b -root ~/some/project
```

`go run ./harnisch/agent` compiles and runs in one step for quick iteration.

The session store uses `mattn/go-sqlite3`, which compiles SQLite's C source via cgo, so a C compiler
(`gcc`) is required.

## Sessions

Every conversation is saved to `~/.local/share/harnisch/sessions.db` (or `$XDG_DATA_HOME/harnisch/`),
a private (0600) SQLite file. Keep it on a local disk, not a network share.

```sh
./bin/agent -sessions -root ~/some/project          # list saved sessions for a workspace
./bin/agent -continue -root ~/some/project          # resume the most recent one
./bin/agent -resume 4727255765cb7b5e -root ~/some/project
./bin/agent -db off                                 # don't save
```

`/session` prints the current session ID. Messages are append-only (enforced by the schema), and
each loop step is saved in a single transaction. After resuming, files must be re-read before
they can be edited.

## Permissions

Reads inside the workspace are allowed automatically. Writes inside the workspace ask first:
`y` allows once, `a` for the rest of the session, `r` remembers the grant for this workspace in
future sessions, and `n [reason]` denies (the reason is passed to the model). Anything else
(outside the workspace, exec, network) can only be allowed once.

`/grants` lists the grants in effect; `/revoke <tool>` or `/revoke all` removes them.

Every permission decision is written to an append-only audit log in the session database *before*
the tool runs; if the write fails, the tool doesn't run. Each entry records the timestamp, the
session ID and workspace root it belongs to, the tool and the accesses in question, and the
verdict with its basis and any reason. When no session is open (e.g. `-db off`) the session ID is
left blank. Revoking grants (`/revoke <tool>` or `/revoke all`) is logged too, as a `revoke`
entry for the affected tool (or `all tools`).

```sh
./bin/agent -audit 50 -root ~/some/project          # last 50 decisions for a workspace
```

## Bash tool and sandbox

The `bash` tool runs commands inside a [bubblewrap](https://github.com/containers/bubblewrap)
sandbox (`apt install bubblewrap`). Every command asks for approval and shows the exact command;
there is no session or saved grant for commands. In the sandbox:

* only the workspace is writable; `/usr`, `/etc` and `/opt` are read-only and nothing else exists
  (your home directory, other disks, and `/run` sockets such as ssh-agent are invisible)
* no network unless started with `-sandbox-net`
* the environment is cleared, so API keys don't leak into commands
* it can't see or signal other processes, gain privileges, or type into your terminal
* `HOME` is a per-workspace directory under `~/.cache/harnisch/sandbox/`, kept between commands so
  build caches persist; `/tmp` is fresh each time
* commands time out (2 minutes by default, 10 at most), and Ctrl-C or a timeout kills everything
  the command started

If bubblewrap is missing or doesn't work (e.g. blocked by AppArmor), the bash tool is disabled; it
never falls back to running unsandboxed. `-no-bash` turns it off.

Not yet limited: CPU, memory and process count. A runaway command can still use the whole machine
until it times out.

## Models Providers Supported

### ollama

Start ollama and verify server functionality with the following command. Note that you can change models to suit, but not all models support tool calling. 

```sh
curl http://localhost:11434/api/chat -d '{
  "model": "qwen3.5:35b",
  "messages": [{"role":"user","content":"List the files in the current directory."}],
  "stream": false,
  "tools": [{"type":"function","function":{
    "name":"list_dir",
    "description":"List directory entries",
    "parameters":{"type":"object","properties":{"path":{"type":"string"}}}
  }}]
}' | jq '.message'
```

### anthropic

Uses the official Go SDK (`internal/provider/anthropic`; nothing outside that package imports it).
Credentials are resolved by the SDK: `ANTHROPIC_API_KEY`, then `ANTHROPIC_AUTH_TOKEN`, then an
`ant auth login` profile.

```sh
./bin/agent -provider anthropic -root ~/some/project              # claude-opus-5-5, effort high
./bin/agent -provider anthropic -model claude-sonnet-5-5 -effort medium
```

- Adaptive thinking with summarized display; thinking blocks are stored with their signatures and
  replayed verbatim, so session history must stay append-only.
- Prompt caching: an explicit breakpoint after tools + system, plus automatic caching on the history.
  Check `/usage` for `cache_read` > 0 after the second turn.
- Server-side refusal fallbacks are on by default (`-no-fallbacks` to disable).

## Contributing

1. create a new PR
2. make sure your code is unit-tested
3. `gofmt -w .` before committing