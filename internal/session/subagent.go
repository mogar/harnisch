package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/mogar/harnisch/internal/agent"
	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/tool"
)

// SubagentTool is the name of the tool that starts a subagent.
const SubagentTool = "subagent"

// Subagent modes: explore gets only the tools that read; general gets the main agent's tools, except
// this one, so a subagent can't start another.
const (
	ModeExplore = "explore"
	ModeGeneral = "general"
)

// maxDescription is the most characters a subagent's description may have. It labels the subagent's
// tool calls and permission prompts, so it must fit on a line.
const maxDescription = 80

// subagentPrompt is the start of a subagent's system prompt; the mode's line and the instructions files
// follow it.
const subagentPrompt = `You are a subagent: another agent has handed you one task in a workspace
directory. Work on it with the tools provided, then reply.

The other agent sees only your final reply, not your tool calls or their output,
so the reply must hold everything it needs: what you found, with file paths and
line numbers, or what you changed. Keep it short and specific. Nobody can answer
questions, so don't ask any; if the task can't be done, say why.

` + toolAdvice

var modeLine = map[string]string{
	ModeExplore: "You can read files but not change them.",
	ModeGeneral: "Changes to files may need the user's approval, as they do for the other agent.",
}

// subagentTool hands a task to a new agent with a fresh context, and returns its final reply. The
// subagent shares the session's provider and permission engine: each of its tool calls is authorized
// and audited like the main agent's, and grants apply to both. It has its own record of what it has
// read (tool.Root.Fork), and, when the session is saved, its own saved session linked to the call.
type subagentTool struct{ s *Session }

type subagentInput struct {
	Description string `json:"description"`
	Prompt      string `json:"prompt"`
	Mode        string `json:"mode"`
}

func (subagentTool) Name() string { return SubagentTool }

func (subagentTool) Description() string {
	return "Hand a self-contained task to a subagent, which works on it with its own tools and a fresh context, " +
		"then returns its final reply. Use it for searches and investigations that would read a lot, so that only " +
		"the answer takes room in your context. The subagent can't see this conversation: the prompt must say " +
		"everything it needs, including what to put in its reply. Mode \"explore\" (the default) can only read; " +
		"\"general\" has your tools and can change files, with the same approvals as you."
}

func (subagentTool) Schema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"description": {
				"type": "string",
				"description": "A few words saying what the subagent is doing, shown to the user, e.g. \"find where config is loaded\"."
			},
			"prompt": {
				"type": "string",
				"description": "The task, with everything the subagent needs to know to do it, and what its reply should contain."
			},
			"mode": {
				"type": "string",
				"enum": ["explore", "general"],
				"description": "\"explore\" (default) to only read files; \"general\" to also change them and run commands."
			}
		},
		"required": ["description", "prompt"]
	}`)
}

func (t subagentTool) Prepare(input json.RawMessage) (tool.Call, error) {
	var in subagentInput
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, fmt.Errorf("invalid input: %w", err)
	}
	in.Description = strings.TrimSpace(in.Description)
	switch {
	case in.Description == "":
		return nil, errors.New("description is required: a few words saying what the subagent is doing")
	case strings.ContainsAny(in.Description, "\r\n"):
		return nil, errors.New("description must be one line")
	case utf8.RuneCountInString(in.Description) > maxDescription:
		return nil, fmt.Errorf("description is longer than %d characters; shorten it and put the details in prompt", maxDescription)
	case strings.TrimSpace(in.Prompt) == "":
		return nil, errors.New("prompt is required: the task, with everything the subagent needs to know")
	}
	if in.Mode == "" {
		in.Mode = ModeExplore
	}
	if _, ok := modeLine[in.Mode]; !ok {
		return nil, fmt.Errorf("mode %q is not \"explore\" or \"general\"", in.Mode)
	}
	return tool.NewCall(func(ctx context.Context) (string, error) {
		return t.run(ctx, in)
	}, permissions.Access{Op: permissions.OpDelegate, Detail: in.Mode + ": " + in.Description}), nil
}

// run runs the subagent to the end of its turn. What would stop the main agent's turn (the user
// interrupting a permission prompt, the audit log failing) is returned as an error, which stops it.
func (t subagentTool) run(ctx context.Context, in subagentInput) (string, error) {
	s := t.s
	label := in.Description
	emit := func(e agent.Event) {
		e.Agent = label
		s.emit(e)
	}
	root := s.root.Fork()
	registry, err := newRegistry(s.tools(root, in.Mode == ModeExplore, emit))
	if err != nil {
		return "", err
	}
	system := subagentPrompt + "\n\n" + modeLine[in.Mode] + s.instructions
	if in.Mode == ModeGeneral {
		system += s.mcpPrompt()
	}
	sub := &agent.Agent{
		Provider:       s.agent.Provider,
		Tools:          registry,
		Permissions:    labeled{auth: s.engine, label: label},
		System:         system,
		MaxTurns:       s.cfg.Subagents.MaxTurns,
		MaxResultBytes: root.ResultLimit(),
		ForgetOutputs:  root.ForgetCalls,
		Events:         emit,
	}
	if s.recorder.store != nil {
		rec := &recorder{store: s.recorder.store, root: s.recorder.root, parent: s.recorder, parentCall: tool.CallID(ctx)}
		sub.Recorder, sub.Auditor = rec, rec
	}

	err = sub.Turn(ctx, in.Prompt)
	s.subUsage = addUsage(s.subUsage, sub.Usage)
	reply := lastReply(sub.Messages)
	switch {
	case err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, agent.ErrNotAudited) || reply == ""):
		return "", fmt.Errorf("the subagent stopped: %w", err)
	case err != nil:
		return fmt.Sprintf("The subagent stopped before it finished (%v). Its last reply was:\n\n%s", err, reply), nil
	case reply == "":
		return "The subagent finished without replying.", nil
	}
	return reply, nil
}

// lastReply returns the text of the last assistant message that has any.
func lastReply(msgs []chat.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != chat.RoleAssistant {
			continue
		}
		if text := strings.TrimSpace(msgs[i].TextContent()); text != "" {
			return text
		}
	}
	return ""
}

// labeled authorizes a subagent's tool calls, telling the prompter which subagent is asking.
type labeled struct {
	auth  agent.Authorizer
	label string
}

func (l labeled) Authorize(ctx context.Context, tool string, accesses []permissions.Access) (permissions.Verdict, error) {
	return l.auth.Authorize(permissions.WithAgent(ctx, l.label), tool, accesses)
}

// SubagentCall reports whether call starts a subagent, and if so its description and mode, for a
// frontend to show. The description is the model's: escape it to show it.
func SubagentCall(call chat.ToolUse) (description, mode string, ok bool) {
	if call.Name != SubagentTool {
		return "", "", false
	}
	var in subagentInput
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return "", "", false
	}
	if in.Mode == "" {
		in.Mode = ModeExplore
	}
	return strings.TrimSpace(in.Description), in.Mode, true
}
