# Harnisch - A safe LLM harness

## TODO

* multi-line support in input
* on maxTurns expiration, request to continue instead of stopping
* on successful edit, provide only a snippet around the change instead of the whole file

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