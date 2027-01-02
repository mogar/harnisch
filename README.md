# Harnisch - A safe LLM harness

> Harnisch - It's not a harness for a draft animal, it's armor for a knight.

## ToDo

* image input
* multi-line support in input
* print bash output in real time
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

The workspace (`-root`, or the current directory) can't be or hold your home directory, or the harness's settings,
sessions or sandbox homes, since the model could then change them: start in a project's directory. That includes a
settings file or database named with `-config` or `-db`, and a repository of dotfiles that
`~/.config/harnisch/config.toml` links to.

Commands and MCP servers need bubblewrap, which takes one more step on recent versions of Ubuntu: see
[Setting up the sandbox](#setting-up-the-sandbox).

The session store uses `mattn/go-sqlite3`, which compiles SQLite's C source via cgo, so a C compiler
(`gcc`) is required.

## Configuration

Settings are read from `~/.config/harnisch/config.toml` (or `$XDG_CONFIG_HOME/harnisch/`), if it
exists. Flags override it, but only the flags you give: with `network = true` in the file,
`-sandbox-net=false` turns network access off for one run. To start a file, print the settings in
effect, with a comment on each:

```sh
mkdir -p ~/.config/harnisch
./bin/agent -show-config > ~/.config/harnisch/config.toml
```

```toml
provider = "anthropic"

[anthropic]
effort = "medium"

[bash]
network = true
```

| Setting | Flag | Default |
|---|---|---|
| `provider` | `-provider` | `ollama` |
| `auto_approve` | `-auto-approve` | `false` |
| `ollama.model`, `openai.model`, `anthropic.model` | `-model` (sets the chosen provider's) | `qwen3.8:27b`; none, must be set; the provider's default |
| `ollama.host`, `openai.host` | `-host` (sets the chosen provider's) | `http://localhost:11434`; `http://localhost:8080` |
| `ollama.num_ctx`, `ollama.num_predict` | `-num-ctx`, `-num-predict` | `32768`, `8192` |
| `openai.max_tokens`, `openai.context_window` | | `16384`, `0` (what the server reports) |
| `openai.reasoning_effort`, `openai.api_key_env` | | empty |
| `anthropic.effort` | `-effort` | `high` |
| `anthropic.fallbacks` | `-no-fallbacks` | `true` |
| `sessions.db` | `-db` | `~/.local/share/harnisch/sessions.db` (under `$XDG_DATA_HOME` instead, if set) |
| `bash.enabled`, `bash.network` | `-no-bash`, `-sandbox-net` | `true`, `false` |
| `instructions.agents_md` | `-no-agents-md` | `true` |
| `subagents.enabled`, `subagents.max_turns` | | `true`, `30` |
| `mcp.enabled`, `mcp.servers.<name>` | `-no-mcp`, none | `true`, none; see [MCP servers](#mcp-servers) |

An unknown or misspelt setting is an error, not ignored. `-config <path>` reads another file, and
`-config off` uses only the defaults and flags.

The file decides where your conversations are sent (`ollama.host`, `openai.host`) and what the sandbox
may do, so it must belong to you and not be writable by anyone else (the harness refuses it otherwise
and says how to fix it). For the same reason there is no config file in the workspace: a cloned repository could
otherwise point the harness at its own server. API keys don't go in the file; see the openai and
anthropic sections.

## Commands

Lines starting with `/` are commands; `/help` lists them. A line whose first word is a path, like
`/etc/hosts looks wrong`, goes to the model. Each command is one entry in the table in
[harnisch/agent/commands.go](harnisch/agent/commands.go), which holds its name, argument, help text and
handler, so `/help` and the usage errors can't fall out of step with what the commands do. To add one,
add an entry there.

## Instructions (AGENTS.md)

Standing instructions for the model go in [AGENTS.md](https://agents.md) files, which are added to the
system prompt:

* `~/.config/harnisch/AGENTS.md` (or `$XDG_CONFIG_HOME/harnisch/`): your own, for every workspace
* `AGENTS.md` in the workspace root: the project's. It comes after yours, and the model is told it is
  the more specific of the two; what you say in the conversation overrides both

They are read at startup and again on `/new`, so edit the file and run `/new` to try a change. The
startup banner names the files it loaded; `-no-agents-md` turns them off.

The workspace's file comes with the project, so anyone may have written it, and it is sent to the
model provider without asking. It is loaded only if it resolves (following symlinks) to a regular text
file inside the workspace that isn't one of the likely secrets listed under Permissions; otherwise the
harness warns and skips it. Like anything the model reads, it can steer the model, but it can't change
which tool calls need your approval.

Each file is in every request, so it is capped at a tenth of the context window (between 4 KB and
32 KB, about 10 KB with the Ollama defaults; `InstructionsShare` in
[internal/tuning](internal/tuning/tuning.go)). A longer file is cut at a line, with a warning, and the
model is told the rest was left out.

## Sessions

Every conversation is saved to `~/.local/share/harnisch/sessions.db` (or `$XDG_DATA_HOME/harnisch/`),
a private (0600) SQLite file. Keep it on a local disk, not a network share.

```sh
./bin/agent -sessions -root ~/some/project          # list saved sessions for a workspace
./bin/agent -continue -root ~/some/project          # resume the most recent one
./bin/agent -resume 4727255765cb7b5e -root ~/some/project
./bin/agent -db off                                 # don't save
```

`/session` prints the current session ID, and `/new` starts a new session without restarting; what you allowed for the old session is asked about again. Messages are append-only (enforced by the schema), and
each loop step is saved in a single transaction. After resuming, files must be re-read before
they can be edited.

## Subagents

The model can hand a self-contained task to a subagent with the `subagent` tool. A subagent starts
with a fresh context: it sees the task the model wrote for it, the system prompt and your AGENTS.md
files, but not the conversation. It works with its own tools and returns only its final reply. A search
that reads twenty files then takes up the room of one answer in the main conversation.

There are two modes:

* `explore` (the default) has only `read_file`, `list_dir` and `grep`, so it can't change anything.
* `general` has the main agent's tools, bash included if it is on.

A subagent can't start another subagent.

Its tool calls go through the same permission checks and the same audit log as the main agent's.
Grants apply to both. A prompt from a subagent names it (`Allow create_file, for subagent "fix the
tests", to:`), and Ctrl-C at that prompt stops the whole turn. Starting a subagent needs no approval,
since it can do nothing the main agent couldn't: it is logged as a `delegate` decision.

In the terminal a subagent's tool calls are shown indented under `[subagent (explore): ...]`. Its
replies aren't shown, since they go to the main agent. A subagent has its own record of what it has
read. The main agent must read a file itself before editing it, and must read it again after a
subagent has changed it.

Each subagent's conversation is saved as a session of its own, linked to the session and the tool call
that started it, and its decisions appear in `-audit` under that session's ID. `-sessions` and
`-continue` skip these sessions, and `-resume` refuses them. `/usage` includes subagents' tokens.

A subagent stops after `subagents.max_turns` responses, and the model is told why. Set
`subagents.enabled = false` to turn subagents off.

## Permissions

Reads inside the workspace are allowed automatically. Writes inside the workspace ask first:
`y` allows once, `a` for the rest of the session (until you quit or use `/new`), `r` remembers the grant for this workspace in
future sessions, and `n [reason]` denies (the reason is passed to the model). Anything else
(outside the workspace, exec, network) can only be allowed once, except that calls to an
[MCP server](#mcp-servers) without network access can be allowed for the session. To be asked less, see
[auto-approval](#working-without-asking).

The prompt shows what a write will change: a new file in full, and for an edit or an overwrite the lines
removed (`-`) and added (`+`). Nothing that changes is left out, so a large file makes a long prompt. Anything typed
or pasted before the prompt appeared is dropped, so that it can't answer it.

Some paths inside the workspace are also asked about every time, whatever grants are in effect:

* **Protected paths** (writes): `.git/`, `.vscode/`, `.idea/`, `.devcontainer/`, `.husky/`, `.claude/`,
  `.github/workflows/`, `AGENTS.md`, `*.code-workspace`, `.envrc` and
  `.gitmodules`, at any depth. Writing to these can run code outside the sandbox later: git hooks and
  config (`core.hooksPath`, `core.fsmonitor`), editor tasks, direnv, CI. Or it can direct a later agent:
  `AGENTS.md` goes in the system prompt, and if it is a symlink, the file it points to is protected too. The same goes for a git directory by
  any other name, such as a bare repository: its `HEAD`, `config`, `config.worktree`, `commondir` and `hooks/` are
  protected, and so is a write that would turn an ordinary directory into one.
* **Likely secrets** (reads and writes): `.env`, `.env.*` and `*.env` (except names such as `.env.example` and
  `example.env`, with `example`, `sample`, `template` or `dist`), `.envrc`, `credentials.json`, `secrets.yaml`,
  `*.tfvars`, private keys (`*.pem`, `*.key`, `id_rsa`, ...), `.netrc`, `.npmrc`, and anything under `.ssh/`,
  `.aws/` and the like. Reading one sends it to the model provider, and
  a write can replace credentials you have no other copy of. `grep` skips these files unless
  it's pointed at one directly, and symlinks to them.

`/grants` lists the grants in effect; `/revoke <tool>` or `/revoke all` removes them.

Every permission decision is written to an append-only audit log in the session database *before*
the tool runs; if the write fails, the tool doesn't run. Each entry records the timestamp, the
session ID and workspace root it belongs to, the tool and the accesses in question, and the
verdict with its basis and any reason. When no session is open (e.g. `-db off`) the session ID is
left blank. Revoking grants (`/revoke <tool>` or `/revoke all`) is logged too, as a `revoke`
entry for the affected tool (or `all tools`), and so is the end of a session grant on `/new`.

```sh
./bin/agent -audit 50 -root ~/some/project          # last 50 decisions for a workspace
```

## Bash tool and sandbox

The `bash` tool runs commands inside a [bubblewrap](https://github.com/containers/bubblewrap)
sandbox (see [Setting up the sandbox](#setting-up-the-sandbox)). Every command asks for approval and shows the exact command,
unless you turn on auto-approval (below); there is no session or saved grant for commands. In the sandbox:

* only the workspace is writable; `/usr`, `/opt` and the parts of `/etc` that common programs need
  (`etcPaths` in [internal/sandbox/sandbox.go](internal/sandbox/sandbox.go); add to it if a tool misses
  its config) are read-only, and nothing else exists (your home directory, other disks, and `/run` sockets such as ssh-agent are invisible)
* the protected paths listed under Permissions (`.git/`, `.vscode/`, `.envrc`, ...) are read-only at
  any depth, so a command can't change hooks, tasks or config that would later run outside the
  sandbox. Git commands that only read (`status`, `diff`, `log`) work; `commit`, `add`, `checkout` and
  the like fail. In a bare repository only the config, the hooks and the like are, so pushing to it works. A
  directory holding one of these can't be deleted by a command either
* a command can still create a protected path that didn't exist (e.g. with `git init`, bare or not). The harness
  prints a warning naming it when the command ends: check it before running git, direnv or an editor
  there. It is read-only for later commands
* no network unless started with `-sandbox-net`
* the environment is cleared, so API keys don't leak into commands
* it can't see or signal other processes, gain privileges, or type into your terminal
* `HOME` is a per-workspace directory under `~/.cache/harnisch/sandbox/`, kept between commands so
  build caches persist; `/tmp` is fresh each time. Config a command writes to `HOME` (`.gitconfig`,
  `.npmrc`, ...) persists too, so one command can affect later ones, though only inside the sandbox.
  Delete the directory to start clean
* commands time out (2 minutes by default, 10 at most), and Ctrl-C or a timeout kills everything
  the command started

If bubblewrap is missing or doesn't work, the bash tool is disabled; it never falls back to running
unsandboxed. `-no-bash` turns it off.

Not yet limited: CPU, memory and process count. A runaway command can still use the whole machine
until it times out.

Not covered inside the sandbox: ordinary project files that you or your tools run (`Makefile`,
`package.json` scripts, ...) stay writable by commands, and protected paths inside `node_modules/` are
neither read-only nor reported.

### Setting up the sandbox

Install bubblewrap, then check it from the terminal you will run the harness in:

```sh
sudo apt install bubblewrap
bwrap --unshare-all --ro-bind / / true && echo ok
```

Ubuntu 23.10 and later keep ordinary programs from making a sandbox, with AppArmor. The check then fails with
a message such as `bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted`, and the harness says that
AppArmor is blocking bubblewrap. Ubuntu 24.04 has a profile that allows it, which isn't in use by default:

```sh
sudo apt install apparmor-profiles
sudo cp /usr/share/apparmor/extra-profiles/bwrap-userns-restrict /etc/apparmor.d/
sudo apparmor_parser -r /etc/apparmor.d/bwrap-userns-restrict
```

It lets `/usr/bin/bwrap` make sandboxes while denying extra privileges to the programs inside. It applies to
everything that uses `/usr/bin/bwrap`, and not to a copy of bubblewrap installed elsewhere. To undo it:

```sh
sudo apparmor_parser -R /etc/apparmor.d/bwrap-userns-restrict
sudo rm /etc/apparmor.d/bwrap-userns-restrict
```

Turning the restriction off altogether (`kernel.apparmor_restrict_unprivileged_userns=0`) works too, but
removes the protection for every program. The result can also differ between terminals: a program started from
an editor such as VS Code may run under the editor's AppArmor profile, which can allow what your usual
terminal doesn't.

### Working without asking

`-auto-approve`, or `auto_approve = true` at the top of the settings file, lets the model edit files in
the workspace and run sandboxed commands without a prompt. The two go together because a command can
change the same files an edit can. It is off by default. While it is on:

* edits to protected paths, likely secrets (both listed under Permissions) and anything outside the
  workspace are still asked about, as are reads of likely secrets
* commands can't read or change likely secrets: opening one fails with "Permission denied", and
  directories such as `.ssh/` look empty. So do directories the harness can't read. Tests that load a
  `*.pem` or `*.key` from the workspace will fail
* commands with network access (`-sandbox-net`) are always asked about; edits are not
* if a command creates a protected path, such as a nested `.git/`, commands and edits are asked about
  again until you restart the harness (`/new` isn't enough), and the model is told so
* every edit and command is still written to the audit log, with the basis `auto_approve`. The terminal
  shortens long commands; `-audit` shows them in full

What you accept by turning it on:

* the model can change or delete any ordinary file in the workspace, including uncommitted work. Commit
  first, or use a separate clone
* it can change files you run later outside the sandbox, such as a `Makefile`. Review the diff first
* secrets are recognised by name only. One in an ordinary file, in git history or in `.git/config` (such
  as a token in a remote's URL) can still be read, and what a command prints goes to the model provider

## MCP servers

[MCP](https://modelcontextprotocol.io) servers are programs that give the model more tools. The harness
runs local ones, each in a bubblewrap sandbox of its own. It doesn't connect to remote servers.

Set one up in your settings file. This is [SolidCraft](#solidcraft), a CAD program:

```toml
[mcp.servers.solidcraft]
command = "/home/me/.local/opt/solidcraft/usr/bin/solidcraft-cli"
args = ["mcp", "--headless", "--compact", "--allow-path", "."]
mounts = ["/home/me/.local/opt/solidcraft"]
write_dir = "models"
```

| Setting | |
|---|---|
| `command`, `args` | The program, by absolute path, run directly rather than through a shell |
| `mounts` | Paths it can read, such as where it is installed. They can't overlap the workspace or go through a symlink |
| `write_dir` | The one directory of the workspace it can see, read-write, and where it starts. The server runs only in workspaces that have this directory. Not allowed with `network` |
| `network` | Gives it network access; off by default |
| `env_from` | Names of environment variables to pass on, e.g. `["GITHUB_TOKEN"]` |
| `timeout_seconds` | The most one call may take; 300 by default |

Then review it, in a workspace that has its `write_dir`:

```sh
mkdir -p ~/some/project/models
./bin/agent -mcp-review -root ~/some/project
```

This shows how the server is launched, starts it if you agree, and asks about its instructions and each of
its tools. **Look for text that tries to direct the model**: what you approve is sent in every request. The
decisions hold in every workspace until what you approved changes. A new or changed tool is then left out,
and a server whose launch settings changed isn't started, until you review it again.

The banner lists the servers, and `/mcp` shows their tools and recent log output. `-no-mcp` turns them all
off. They need the session store, so `-db off` turns them off too.

### What a server can do

* It sees the same system directories as commands do, its `mounts`, its `write_dir`, and a home directory of
  its own under `~/.cache/harnisch/mcp/`; not your home directory, the rest of the workspace or your
  environment. If the [sandbox](#setting-up-the-sandbox) doesn't work, the server doesn't start.
* In `write_dir`, protected paths (see [Permissions](#permissions)) are read-only and likely secrets hidden,
  as they were when the server started.
* Every call asks for approval and shows exactly what will be sent. `a` allows all of that server's tools for
  the session, if it has no network access. That ends when you quit, on `/new`, or with
  `/revoke mcp:<server>`, and can't be saved. It also ends, with a warning, if the server creates a protected
  path such as `models/.envrc`. `-auto-approve` doesn't cover MCP servers.
* Starts, reviews and calls are in the audit log.
* Subagents in `general` mode can use the tools, with the same approvals. Those in `explore` mode can't.

Only text comes back to the model; images are replaced by a note. Resources, prompts, and servers' requests
for input or completions aren't supported.

A server keeps its state between calls, so `/new` restarts it. If it crashes, the next call starts it again
and the model is told that unsaved work is gone. The failed call isn't repeated, since it may have taken
effect.

What you accept by using one:

* under a session grant, it can change or delete anything in `write_dir` without asking. Commit first
* with `network = true` it can reach services on this machine too, such as Ollama, and can send anything it is
  given, including a token from `env_from`, anywhere
* what its tools return can try to steer the model, as anything the model reads can
* an update to the program isn't noticed unless it changes the tools' definitions
* its definitions take room in every request. The review shows how much, and the harness warns if it is a lot

### SolidCraft

In the sandbox SolidCraft runs without its window and can't connect to one that is open, so open the files it
saves to look at a part. It can only open files in `models/`; copy others there first. Its tools take about
a quarter of the default Ollama window, so raise `-num-ctx` if the model fits in memory with more.

To run the test that builds a part with the real program:

```sh
HARNISCH_SOLIDCRAFT=~/.local/opt/solidcraft go test -run TestSolidCraft ./internal/session
```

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

The harness asks for a 32k-token context window (`-num-ctx 32768`). Ollama's own default is much
smaller, and when a conversation doesn't fit it silently drops the oldest messages. A larger window
needs more memory; if the model no longer fits on your GPU, lower `-num-ctx`. `-num-ctx 0` leaves it
to the server.

If the server is another machine, connect through an SSH tunnel (see
[Serving Local Models](#serving-local-models)). The harness warns at startup if the connection would cross
the network unencrypted, and it never follows a redirect to another address.

`-num-predict` (default 8192) caps each response, thinking included, and is reserved out of the
window: with the defaults a request may hold about 24.6k tokens. A response that hits the cap stops
the turn ("hit the output token limit"); if that happens often with a thinking model, raise it, at
the cost of room for the conversation.

### openai

For models you serve yourself behind an OpenAI-compatible API, such as [Loom](https://loom-fun.dev/). It
uses streaming chat completions (`/v1/chat/completions`) and the model list (`/v1/models`); OpenAI's own
service isn't a target. It has been written against Loom's API; other servers may differ in details.

With Loom, listen only on the loopback address, since Loom has no authentication:

```sh
loom-serve --model=<package> --device=amdgpu --listen=127.0.0.1:8080
```

In Loom 0.3.0 that address also serves the management API, which commands run with `-sandbox-net` can
reach, through a tunnel too. Later versions can limit a listener to inference with
`--listen=infer@127.0.0.1:8080`; 0.3.0 rejects that as an invalid address.

Then give the harness the model's ID, as the server lists it:

```sh
curl -s http://localhost:8080/v1/models | jq -r '.data[].id'
./bin/agent -provider openai -model <id> -root ~/some/project
```

If the server is another machine, connect through an SSH tunnel (see
[Serving Local Models](#serving-local-models)). The harness warns at startup if the connection would cross
the network unencrypted, and it never follows a redirect to another address.

- The model and its server must support tool calls. Loom leaves them to the model package, so check the
  model's card.
- The context window and output limit are read from the model list at startup. For a server that doesn't
  report them, set `context_window`; otherwise requests aren't checked against the window.
- `max_tokens` (default 16384) caps each response, thinking included, and is reserved out of the window.
  It is lowered, with a warning, to what the server allows and to at most half the window.
- `reasoning_effort` is passed on as it is; the model decides which levels it accepts.
- No API key is sent unless `api_key_env` names the environment variable that holds it. `OPENAI_API_KEY`
  isn't used on its own, so a key for OpenAI's service can't reach another server by accident.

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
- At startup the model's context window and output limit are looked up with the Models API. If the
  lookup fails, requests aren't checked against the window.

## Serving Local Models

When using a provider such as llama.cpp or loom on a networked machine, the packets between the computer running the Harnisch agent and the LLM may be exposed. This can be easily prevented by ensuring that the LLM server is only on a loopback address. The agent-machine can then be connected to it via an SSH tunnel.

On the server, set up local loopback with something like `--listen=infer@127.0.0.1:8080`.

On the agent machine, set up the SSh tunnel:

```bash
ssh -N -L 127.0.0.1:8080:127.0.0.1:8080 <server>
```

## Context window

After each turn the harness prints how full the context window is, e.g.
`[context: 18.2k of 24.6k tokens (74%)]`; `/usage` shows it too. Before each request it estimates the
request's size and refuses to send one that won't fit, since Ollama would silently drop the oldest
messages. If a request doesn't fit (or the model runs out of room mid-response), the harness
compacts the conversation, as below, and tries once more. If it still doesn't fit and your message is
what tipped it over, it isn't sent or kept; otherwise `/new` starts a fresh session.

The estimate converts the request's bytes to tokens at the rate the provider's last report showed. The
first request of a run uses a cautious guess of 3 bytes per token, so a resumed long session may be
refused when it would just fit; reports that look like they left out cached tokens are ignored.

To make the window last:

- Each tool result is capped at about a tenth of the window (between 4 KB and 32 KB; about 10 KB with
  the Ollama defaults). `read_file` pages a large file within that cap, and bash keeps the start and
  end of long output. Files over 10 MB can't be read or edited with the file tools, though `grep` can search one
  of up to 64 MB.
- An edit returns only the changed lines with 5 lines on each side, and `create_file` returns just
  the line count. The lines an edit shows count as read, so the model can go on editing them.
- For Ollama and OpenAI-compatible servers, thinking from earlier turns isn't sent back; only the current turn's is. The stored
  session keeps all of it. (Anthropic keeps it, since removing it would break the prompt cache.)
- The system prompt asks the model to use `grep` and partial reads rather than reading whole files.
- When a request would fill 70% of the window, the output of older tool calls is replaced with a
  note (`[this output was removed …]`), until the conversation is under 40%. Output that a later,
  identical call repeated (e.g. the same file read again) goes first, then the oldest. The last three
  steps' output, and results under 256 bytes, are kept. A trimmed call's long string inputs (e.g. a
  file's contents passed to `create_file`) are shortened too, except in messages with signed
  thinking, which Anthropic requires to be sent back unchanged. Trimming happens in one large step
  rather than a little each turn, so the start of the conversation stays the same between requests
  and the prompt cache keeps working. The harness prints a line when it trims, and the stored session
  keeps everything.
- Lines the model saw only in trimmed output no longer count as read, so it must read them again
  before editing them.
- If the model re-runs calls whose output was trimmed (two by default: the same tool with the same
  input, after the trim), it is going round in a loop of reading and losing the same files. The
  harness then summarizes the conversation instead of trimming more, so what it learned from them is
  kept.
- If trimming can't bring a request under 70%, the conversation is compacted: the model writes a
  summary of the earlier part (the user's requests and constraints, what was done and learned, the
  files involved, decisions, and the next step), which replaces it. The latest messages, up to a fifth
  of the window, are kept as they were, along with the user's latest request word for word. The
  summary request carries the earlier conversation as a plain transcript, with tool output shortened
  to fit, and no tools. It runs automatically only if it would summarize at least a quarter of the
  window.
- `/compact [focus]` compacts on demand; the optional focus says what the summary should pay most
  attention to, e.g. `/compact the failing parser tests`.
- All the thresholds and sizes above are in [internal/tuning](internal/tuning/tuning.go), with notes
  on what each one changes and which to adjust for common symptoms (read loops, frequent trimming,
  forgetting after a compaction).
- A compaction is stored as a marker message in the session, so the history stays append-only and
  complete, and a resumed session continues from the summary. Files read before a compaction must be
  read again before they can be edited.

## Contributing

1. create a new PR
2. make sure your code is unit-tested
3. `gofmt -w .` before committing