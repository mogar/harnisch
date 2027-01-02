// Package session runs one conversation with the model in one workspace: it builds the provider, the
// tools (with the sandbox), the permission engine and the instructions from the settings, connects them
// to the session store, and runs turns. Frontends (the terminal today) drive a Session and show its
// events; nothing here reads from or writes to a terminal.
package session

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/config"
	"github.com/mogar/harnisch/internal/instructions"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/provider"
	"github.com/mogar/harnisch/internal/provider/anthropic"
	"github.com/mogar/harnisch/internal/provider/ollama"
	"github.com/mogar/harnisch/internal/provider/openai"
	"github.com/mogar/harnisch/internal/sandbox"
	"github.com/mogar/harnisch/internal/store"
	"github.com/mogar/harnisch/internal/tool"
)

// DefaultSystemPrompt is the system prompt before any instructions files are added.
const DefaultSystemPrompt = `You are a coding assistant operating inside a workspace directory.

` + toolAdvice + `

Answer concisely.`

// toolAdvice is how to use the tools, for the main agent and subagents alike.
const toolAdvice = `Use the provided tools to inspect files before answering questions about them.
Do not guess at file contents. If a tool returns an error, read the error and
adjust rather than repeating the same call.

Your context window is limited, so spend it carefully. Find code with grep and
read just the lines you need with read_file's offset and limit, rather than
whole files. An edit's result shows the changed lines, so don't re-read a file
to check an edit.`

// limitsTimeout bounds the lookup of the model's limits at startup.
const limitsTimeout = 15 * time.Second

// ErrBusy is returned when a turn, compaction or reset is asked for while another is running.
var ErrBusy = errors.New("the session is busy with another request")

// Options describe the session to start.
type Options struct {
	Config    config.Config // validated settings
	Workspace string        // the workspace root; tools resolve paths against it
	// SettingsFile is the file Config came from, if it isn't the default one. It can't be in the workspace.
	SettingsFile string
	// Store saves the session and keeps the audit log and saved grants. nil saves nothing. It is shared,
	// so the caller opens and closes it (see OpenStore).
	Store *store.Store
	// Prompter, if set, returns what asks the user to approve tool calls in the session's workspace.
	// Without one, only what policy allows unasked runs (reads inside the workspace).
	Prompter func(permissions.Workspace) permissions.Prompter
	// Events, if set, is told what happens during turns and compactions, as it happens. Text in events is
	// as produced: the frontend escapes it for its medium.
	Events func(agent.Event)
	// Resume continues the stored session with this ID; Continue continues the workspace's most recent
	// one. Both need Store.
	Resume   string
	Continue bool
}

// Info describes a session as it started, for the frontend to show.
type Info struct {
	Provider, Model string
	Workspace       string // absolute and symlink-resolved
	Saving          bool   // the session is saved to the store
	Resumed         int    // messages continued from the store; 0 for a new session
	Instructions    string // the instructions files loaded, e.g. "AGENTS.md (42 lines)"; "" for none
	Bash            Bash
	AutoApprove     bool // files in the workspace are edited without asking; see also Bash.AutoApprove
	SavedGrants     int  // permission grants remembered for this workspace
	Approvals       bool // a prompter can ask the user to approve calls
	MCP             []MCPStatus
	Subagents       bool     // the model can hand tasks to subagents
	Warnings        []string // problems that don't stop the session, worded for the user
}

// Bash describes the bash tool's state.
type Bash struct {
	Enabled     bool   // offered to the model
	Network     bool   // its sandbox has network access
	AutoApprove bool   // its commands run without asking
	Unavailable string // why it was wanted but couldn't be offered; "" if it was, or wasn't wanted
}

// Reload reports the instructions files read again when a new conversation starts.
type Reload struct {
	Instructions string   // as Info.Instructions
	Warnings     []string // problems with the files
}

// Session is one conversation in one workspace. Send, Compact and Reset run one at a time and refuse
// with ErrBusy while another runs; the other methods wait for it to finish.
type Session struct {
	info     Info
	cfg      config.Config
	agent    *agent.Agent
	root     *tool.Root
	engine   *permissions.Engine
	recorder *recorder
	events   func(agent.Event)
	// sandbox is the bash tool's sandbox, or nil if bash is off or unavailable here.
	sandbox *sandbox.Config
	// instructions is the instructions files' part of the system prompt, which subagents get too.
	instructions string
	// mcp holds the MCP servers whose tools the model is offered, and mcpOff the ones it isn't, and why.
	mcp    []*mcpServer
	mcpOff []MCPStatus
	// subUsage is the tokens subagents have used since the session (or the last Reset) started.
	subUsage provider.Usage

	mu sync.Mutex // held while the agent is in use
}

// New starts a session. The caller must Close it.
func New(ctx context.Context, opts Options) (_ *Session, err error) {
	cfg := opts.Config
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if opts.Store == nil && (opts.Resume != "" || opts.Continue) {
		return nil, errors.New("resuming a session needs the session store, which is off")
	}
	root, err := tool.NewRoot(opts.Workspace)
	if err != nil {
		return nil, fmt.Errorf("workspace root: %w", err)
	}
	if err := checkWorkspace(root, cfg, opts.SettingsFile); err != nil {
		return nil, err
	}
	s := &Session{
		cfg:      cfg,
		root:     root,
		recorder: &recorder{store: opts.Store, root: root.Dir()},
		events:   opts.Events,
	}
	s.info.Workspace = root.Dir()
	defer func() {
		if err != nil {
			s.stopMCP()
		}
	}()

	llm := s.newProvider(ctx)
	s.info.Provider, s.info.Model = llm.Name(), llm.Model()
	// Size tool results to the context window, so one result can't crowd out the conversation.
	root.SetResultLimit(tool.ResultLimit(llm.Capabilities().MaxInputTokens))

	var resumed []chat.Message
	if opts.Resume != "" || opts.Continue {
		if resumed, err = s.load(ctx, opts.Store, opts.Resume); err != nil {
			return nil, err
		}
	}

	s.startMCP(ctx, llm.Capabilities().MaxInputTokens, resumed != nil)
	registry, err := s.newTools(ctx)
	if err != nil {
		return nil, err
	}

	var prompter permissions.Prompter
	if opts.Prompter != nil {
		prompter = opts.Prompter(root)
	}
	s.info.Approvals = prompter != nil
	s.engine = permissions.NewEngine(root, prompter)
	if cfg.AutoApprove {
		s.engine.AutoApproveWrites()
		s.info.AutoApprove = true
	}
	if s.info.Bash.AutoApprove {
		s.engine.AutoApproveExec(tool.Bash{}.Name())
	}

	for _, m := range s.mcp {
		// With network access a server could send what it is given anywhere, so those calls are always
		// asked about.
		if !m.cfg.Network {
			s.engine.AllowServerGrants(m.name)
		}
	}

	s.agent = &agent.Agent{
		Provider:       llm,
		Tools:          registry,
		Permissions:    s.engine,
		MaxResultBytes: root.ResultLimit(),
		ForgetOutputs:  root.ForgetCalls,
		Events:         opts.Events,
	}
	if opts.Store != nil {
		s.info.Saving = true
		s.agent.Recorder = s.recorder
		s.agent.Auditor = s.recorder
		if err := s.engine.UseGrantStore(ctx, &grantStore{rec: s.recorder}); err != nil {
			return nil, err
		}
		s.info.SavedGrants = len(s.engine.Grants())
	}
	if resumed != nil {
		s.agent.Resume(resumed)
		s.info.Resumed = len(resumed)
	}
	r := s.loadSystem()
	s.info.Instructions = r.Instructions
	s.info.Warnings = append(s.info.Warnings, r.Warnings...)
	return s, nil
}

// newProvider builds the model provider the settings name. A failure to look up the model's limits
// only means requests aren't checked against them, so it is a warning.
func (s *Session) newProvider(ctx context.Context) provider.Provider {
	switch s.cfg.Provider {
	case "anthropic":
		// Credentials come from the SDK's standard resolution: ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN,
		// or an `ant auth login` profile.
		c := anthropic.New(s.cfg.Anthropic.Model, anthropic.Options{
			Effort:           s.cfg.Anthropic.Effort,
			DisableFallbacks: !s.cfg.Anthropic.Fallbacks,
		})
		lookupCtx, cancel := context.WithTimeout(ctx, limitsTimeout)
		defer cancel()
		if err := c.LoadLimits(lookupCtx); err != nil {
			s.warn(fmt.Sprintf("the model's context window is unknown, so requests aren't checked against it: %v", err))
		}
		return c
	case "openai":
		set := s.cfg.OpenAI
		opts := openai.Options{
			MaxTokens:       set.MaxTokens,
			ContextWindow:   set.ContextWindow,
			ReasoningEffort: set.ReasoningEffort,
		}
		if set.APIKeyEnv != "" {
			if opts.APIKey = os.Getenv(set.APIKeyEnv); opts.APIKey == "" {
				s.warn(fmt.Sprintf("openai.api_key_env names %s, which isn't set, so no API key is sent", set.APIKeyEnv))
			}
		}
		s.warnIfExposed(set.Host)
		c := openai.New(set.Host, set.Model, opts)
		lookupCtx, cancel := context.WithTimeout(ctx, limitsTimeout)
		defer cancel()
		warnings, err := c.LoadLimits(lookupCtx)
		for _, w := range warnings {
			s.warn(w)
		}
		if err != nil {
			s.warn(fmt.Sprintf("couldn't look up the model's limits: %v", err))
		}
		if c.Capabilities().MaxInputTokens == 0 {
			s.warn("the model's context window is unknown, so requests aren't checked against it; set openai.context_window")
		}
		return c
	default: // "ollama"; Validate allows nothing else
		s.warnIfExposed(s.cfg.Ollama.Host)
		c := ollama.New(s.cfg.Ollama.Host, s.cfg.Ollama.Model)
		c.NumCtx = s.cfg.Ollama.NumCtx
		c.NumPredict = s.cfg.Ollama.NumPredict
		return c
	}
}

// warnIfExposed tells the user if the conversation would cross a network unencrypted on its way to host.
func (s *Session) warnIfExposed(host string) {
	if exposed(host) {
		s.warn(fmt.Sprintf("the connection to %s isn't encrypted: others on the network may be able to read the conversation, "+
			"file contents included. An SSH tunnel or https prevents that", host))
	}
}

// exposed reports whether requests to host cross a network unencrypted.
func exposed(host string) bool {
	u, err := url.Parse(host)
	if err != nil || u.Scheme != "http" {
		return false
	}
	name := u.Hostname()
	ip := net.ParseIP(name)
	return !strings.EqualFold(name, "localhost") && (ip == nil || !ip.IsLoopback())
}

// newTools builds the main agent's tools. The bash tool only exists if the sandbox works here; commands
// never run unsandboxed.
func (s *Session) newTools(ctx context.Context) (*tool.Registry, error) {
	if s.cfg.Bash.Enabled {
		home, err := sandbox.HomeFor(s.root.Dir())
		if err != nil {
			return nil, err
		}
		// With network access a command could send what it reads anywhere, so those are always asked about.
		auto := s.cfg.AutoApprove && !s.cfg.Bash.Network
		if s.cfg.AutoApprove && !auto {
			s.warn("auto_approve doesn't cover commands while they have network access; each one will be asked about")
		}
		sbx := sandbox.Config{Workspace: s.root.Dir(), HomeDir: home, Network: s.cfg.Bash.Network, HideSecrets: auto}
		if err := sbx.Check(ctx); err != nil {
			s.info.Bash.Unavailable = err.Error()
		} else {
			s.sandbox = &sbx
			s.info.Bash.Enabled = true
			s.info.Bash.Network = s.cfg.Bash.Network
			s.info.Bash.AutoApprove = auto
		}
	}
	tools := s.tools(s.root, false, s.emit)
	if s.cfg.Subagents.Enabled {
		tools = append(tools, subagentTool{s: s})
		s.info.Subagents = true
	}
	return newRegistry(tools)
}

// tools returns the file tools, and bash if it is available, working on root. readOnly leaves out every
// tool that can change anything. emit reports the bash tool's warnings.
func (s *Session) tools(root *tool.Root, readOnly bool, emit func(agent.Event)) []tool.Tool {
	tools := []tool.Tool{
		tool.ReadFile{Root: root},
		tool.ListDir{Root: root},
		tool.Grep{Root: root},
	}
	if readOnly {
		return tools
	}
	tools = append(tools, tool.FindReplaceInFile{Root: root}, tool.CreateFile{Root: root})
	if s.sandbox != nil {
		tools = append(tools, tool.Bash{Root: root, Sandbox: *s.sandbox, AutoApproved: s.commandsAutoApproved, Warn: func(msg string) {
			// The user has something to check before the model does more on its own.
			if s.engine.StopAutoApprove() {
				msg += ". Commands and edits will be asked about for the rest of this session"
			}
			emit(agent.Event{Kind: agent.EventWarning, Text: msg})
		}})
	}
	for _, m := range s.mcp {
		for _, def := range m.tools {
			tools = append(tools, mcpTool{server: m, def: def, emit: emit})
		}
	}
	return tools
}

// commandsAutoApproved reports whether commands run without asking now, unlike Info, which says how the
// session started.
func (s *Session) commandsAutoApproved() bool {
	return s.engine.AutoApprovesExec(tool.Bash{}.Name())
}

func newRegistry(tools []tool.Tool) (*tool.Registry, error) {
	registry := tool.NewRegistry()
	for _, t := range tools {
		if err := registry.Register(t); err != nil {
			return nil, err
		}
	}
	return registry, nil
}

// load reads the stored session with the given ID, or the workspace's most recent one if id is "".
func (s *Session) load(ctx context.Context, st *store.Store, id string) ([]chat.Message, error) {
	if id == "" {
		recent, err := st.List(ctx, s.root.Dir(), 1)
		if err != nil {
			return nil, err
		}
		if len(recent) == 0 {
			return nil, fmt.Errorf("no saved sessions for %s", s.root.Dir())
		}
		id = recent[0].ID
	}
	sess, err := st.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("session %s: %w", id, err)
	}
	// Stored tool calls and results refer to paths in that session's workspace.
	if sess.ParentID != "" {
		return nil, fmt.Errorf("session %s is a subagent's conversation; resume session %s, which started it", id, sess.ParentID)
	}
	if sess.ProjectRoot != s.root.Dir() {
		return nil, fmt.Errorf("session %s belongs to workspace %s; run with -root %s", id, sess.ProjectRoot, sess.ProjectRoot)
	}
	msgs, err := st.Messages(ctx, id)
	if err != nil {
		return nil, err
	}
	s.recorder.id = id
	return msgs, nil
}

// loadSystem sets the system prompt, reading the instructions files afresh.
func (s *Session) loadSystem() Reload {
	if !s.cfg.Instructions.AgentsMD {
		s.agent.System = DefaultSystemPrompt + s.mcpPrompt()
		s.instructions = ""
		return Reload{}
	}
	opts := instructions.Options{
		Workspace: s.root,
		Limit:     instructions.Limit(s.agent.Provider.Capabilities().MaxInputTokens),
	}
	if path, err := instructions.UserFile(); err == nil {
		opts.UserFile = path
	}
	ins, warns := instructions.Load(opts)
	s.instructions = ins.Prompt()
	s.agent.System = DefaultSystemPrompt + s.instructions + s.mcpPrompt()
	return Reload{Instructions: ins.Summary(), Warnings: warns}
}

func (s *Session) warn(msg string) { s.info.Warnings = append(s.info.Warnings, msg) }

func (s *Session) emit(e agent.Event) {
	if s.events != nil {
		s.events(e)
	}
}

// Info describes the session as it started.
func (s *Session) Info() Info { return s.info }

// Send sends the user's message and runs the turn to completion, reporting its progress as events.
// Cancelling ctx stops it; what happened so far is kept.
func (s *Session) Send(ctx context.Context, text string) error {
	if !s.mu.TryLock() {
		return ErrBusy
	}
	defer s.mu.Unlock()
	return s.agent.Turn(ctx, text)
}

// Compact summarizes the conversation so far to free up context, keeping the latest messages. focus,
// if not empty, says what the summary should pay most attention to.
func (s *Session) Compact(ctx context.Context, focus string) error {
	if !s.mu.TryLock() {
		return ErrBusy
	}
	defer s.mu.Unlock()
	return s.agent.Compact(ctx, focus)
}

// Reset starts a new conversation in the same workspace, reading the instructions files again so edits
// to them take effect. MCP servers start afresh, so that nothing they hold from the old conversation is left.
// What the user allowed for the session, MCP servers included, is asked about again; saved grants stay. The previous conversation stays saved; previous is its ID ("" if it was never
// saved).
func (s *Session) Reset() (previous string, r Reload, err error) {
	if !s.mu.TryLock() {
		return "", Reload{}, ErrBusy
	}
	defer s.mu.Unlock()
	s.agent.Reset()
	s.subUsage = provider.Usage{}
	s.root.ForgetSeen()
	s.stopMCP()
	s.endSessionGrants("the conversation ended")
	previous = s.recorder.id
	s.recorder.id = "" // the next message creates a new session
	return previous, s.loadSystem(), nil
}

// endSessionGrants makes what the user allowed for the session be asked about again, and logs it.
func (s *Session) endSessionGrants(reason string) {
	for _, g := range s.engine.EndSessionGrants() {
		s.logGrantEnd(context.Background(), g.Tool, reason)
	}
}

// Close ends the session, stopping its MCP servers. It waits for a running turn.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopMCP()
}

// ID returns the stored session's ID, for resuming it, or "" if nothing has been saved yet.
func (s *Session) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recorder.id
}

// Usage returns the tokens used since the session (or the last Reset) started, subagents' included.
func (s *Session) Usage() provider.Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return addUsage(s.agent.Usage, s.subUsage)
}

func addUsage(a, b provider.Usage) provider.Usage {
	return provider.Usage{
		InputTokens:      a.InputTokens + b.InputTokens,
		OutputTokens:     a.OutputTokens + b.OutputTokens,
		CacheReadTokens:  a.CacheReadTokens + b.CacheReadTokens,
		CacheWriteTokens: a.CacheWriteTokens + b.CacheWriteTokens,
	}
}

// ContextUse returns how full the model's context window is.
func (s *Session) ContextUse() agent.ContextUse {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agent.ContextUse()
}

// Grants lists the permission grants in effect.
func (s *Session) Grants() []permissions.GrantInfo { return s.engine.Grants() }

// Revoke removes the grants for a tool, or all of them when tool is "", and reports how many. It waits
// for a running turn, whose first save may create the session the revocation is logged against.
func (s *Session) Revoke(ctx context.Context, tool string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.engine.Revoke(ctx, tool)
}

// OpenStore opens the session store the settings name, or returns nil if saving is off. The caller
// closes it.
func OpenStore(cfg config.Config) (*store.Store, error) {
	path, err := cfg.DBPath()
	if err != nil {
		return nil, err
	}
	switch path {
	case "off":
		return nil, nil
	case "":
		if path, err = store.DefaultPath(); err != nil {
			return nil, err
		}
	}
	st, err := store.Open(path)
	if err != nil {
		return nil, fmt.Errorf("session store: %w", err)
	}
	return st, nil
}
