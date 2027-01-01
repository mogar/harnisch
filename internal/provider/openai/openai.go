// Package openai implements provider.Provider for servers that speak OpenAI's chat completions API, such
// as Loom. It is meant for models you serve yourself, not for OpenAI's own service: it implements only
// streaming chat completions and the model list.
package openai

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
)

// Name is the provider's name in settings and stored sessions.
const Name = "openai"

const (
	// headerTimeout bounds the wait for a response to start. It is long because a server may first have to
	// load the model's weights, or finish other requests.
	headerTimeout = 10 * time.Minute
	// maxLine is the longest line accepted in a stream. Loom sends all of a response's tool calls on one
	// line, which then holds the whole contents of any file being written.
	maxLine = 16 << 20
	// maxModelList bounds the model list's size in bytes, and maxListed how many models an error names.
	maxModelList = 4 << 20
	maxListed    = 20
)

// Options configure a Client.
type Options struct {
	// MaxTokens caps the tokens in a response, thinking included. It is always sent, since a server's own
	// default can be very small (Loom's is 512).
	MaxTokens int
	// ContextWindow is the context window in tokens, for a server that doesn't report it, or to use less
	// than it reports; 0 relies on the server.
	ContextWindow int
	// ReasoningEffort is passed to the server as it is; "" leaves it to the model.
	ReasoningEffort string
	// APIKey is sent as a bearer token; "" sends none.
	APIKey string
}

// Client talks to one model on one server. It doesn't change after LoadLimits, so agents can share it.
type Client struct {
	base      string // the API's root, ending in /v1
	model     string
	opts      Options
	maxTokens int // opts.MaxTokens, lowered to what the model allows
	window    int // the context window; 0 if unknown
	http      *http.Client
}

// New returns a client for the server at host, e.g. "http://localhost:8080"; a trailing /v1 is allowed,
// since that is how these servers' addresses are often given.
func New(host, model string, opts Options) *Client {
	// Start from the default transport to keep its proxy settings and dial and TLS timeouts.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = headerTimeout
	return &Client{
		base:      strings.TrimSuffix(strings.TrimRight(host, "/"), "/v1") + "/v1",
		model:     model,
		opts:      opts,
		maxTokens: opts.MaxTokens,
		window:    opts.ContextWindow,
		http: &http.Client{
			Transport: transport,
			// The user chose where the conversation goes; the server doesn't get to send it elsewhere.
			CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				return fmt.Errorf("the server redirected to %s, which is not followed; if you trust that address, set it as the host", req.URL.Redacted())
			},
		},
	}
}

func (c *Client) Name() string  { return Name }
func (c *Client) Model() string { return c.model }

func (c *Client) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Thinking:          true,
		ToolUse:           true,
		ParallelToolCalls: true,
		EditFormat:        "whole_file", // as for Ollama: small models can struggle with exact-match replacement
		MaxInputTokens:    c.maxInput(),
		// Whether the model's chat template uses earlier thinking varies; dropping it saves room either way.
		CurrentThinkingOnly: true,
	}
}

// maxInput is the prompt budget: the window less the room reserved for the response.
func (c *Client) maxInput() int {
	return max(c.window-c.maxTokens, 0)
}

// Limits

type wireModel struct {
	ID string `json:"id"`
	// ContextLength and Limits are Loom's additions to OpenAI's format.
	ContextLength int `json:"context_length"`
	Limits        struct {
		MaxOutputTokens int `json:"max_output_tokens"`
	} `json:"limits"`
}

// LoadLimits looks up the model's context window and output limit in the server's model list. Call it
// before the first request and before sharing the client. An error means the limits are unknown, apart
// from any in the options; the client still works. The warnings say which settings had to be changed.
func (c *Client) LoadLimits(ctx context.Context) (warnings []string, err error) {
	m, err := c.lookUp(ctx)
	if m.ContextLength > 0 && (c.window == 0 || m.ContextLength < c.window) {
		if c.window > 0 {
			warnings = append(warnings, fmt.Sprintf("context_window is %d, but the server allows %d; using that", c.window, m.ContextLength))
		}
		c.window = m.ContextLength
	}
	limit, why := c.maxTokens, ""
	if n := m.Limits.MaxOutputTokens; n > 0 && n < limit {
		limit, why = n, "the server allows no more"
	}
	// Loom refuses a request whose prompt and output limit together exceed the window, so a large limit
	// would leave no room for the conversation.
	if half := c.window / 2; half > 0 && half < limit {
		limit, why = half, fmt.Sprintf("the context window is %d tokens, and half is kept for the conversation", c.window)
	}
	if limit < c.maxTokens {
		warnings = append(warnings, fmt.Sprintf("max_tokens lowered from %d to %d: %s", c.maxTokens, limit, why))
		c.maxTokens = limit
	}
	return warnings, err
}

// lookUp finds the model in the server's list.
func (c *Client) lookUp(ctx context.Context) (wireModel, error) {
	resp, err := c.do(ctx, http.MethodGet, "/models", nil)
	if err != nil {
		return wireModel{}, err
	}
	defer resp.Body.Close()
	var list struct {
		Data []wireModel `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxModelList)).Decode(&list); err != nil {
		return wireModel{}, fmt.Errorf("reading the server's model list: %w", err)
	}
	var ids []string
	for _, m := range list.Data {
		if m.ID == c.model {
			return m, nil
		}
		ids = append(ids, m.ID)
	}
	if len(ids) == 0 {
		return wireModel{}, fmt.Errorf("the server has no model %q; it lists none", c.model)
	}
	more := ""
	if len(ids) > maxListed {
		ids, more = ids[:maxListed], ", ..."
	}
	return wireModel{}, fmt.Errorf("the server has no model %q; it has: %s%s", c.model, strings.Join(ids, ", "), more)
}

// do sends a request and returns its response, or an error if the status isn't 200.
func (c *Client) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.opts.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.opts.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096)) // enough for any error worth showing
		var e struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && present(e.Error) {
			return nil, fmt.Errorf("request failed: %d: %w", resp.StatusCode, serverError(e.Error))
		}
		return nil, fmt.Errorf("request failed: %d: %s", resp.StatusCode, bytes.TrimSpace(b))
	}
	return resp, nil
}

// present reports whether an optional JSON value was given and isn't null.
func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// serverError turns the error a server reported into a Go error, marking one for a prompt too long for
// the context window as provider.ErrContextWindow.
func serverError(raw json.RawMessage) error {
	var e struct {
		Message string `json:"message"`
		Code    any    `json:"code"` // a string from Loom and OpenAI, a number from some servers
	}
	if json.Unmarshal(raw, &e) != nil || e.Message == "" {
		return fmt.Errorf("the server reported an error: %s", raw)
	}
	// Loom uses OUT_OF_RANGE for other limits too, so its message has to settle it.
	if e.Code == "context_length_exceeded" ||
		(e.Code == "OUT_OF_RANGE" && strings.Contains(e.Message, "available context size")) {
		return fmt.Errorf("%w: %s", provider.ErrContextWindow, e.Message)
	}
	if e.Code != nil {
		return fmt.Errorf("%s (%v)", e.Message, e.Code)
	}
	return errors.New(e.Message)
}

// wire types
// Use struct fields instead of maps to ensure JSON key order is deterministic.

type wireFunction struct {
	Name string `json:"name"`
	Args string `json:"arguments"` // JSON, as a string
}

type wireToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	Reasoning  string         `json:"reasoning_content,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type wireToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type wireStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireRequest struct {
	Model           string            `json:"model"`
	Messages        []wireMessage     `json:"messages"`
	Tools           []wireToolDef     `json:"tools,omitempty"`
	Stream          bool              `json:"stream"`
	StreamOptions   wireStreamOptions `json:"stream_options"`
	MaxTokens       int               `json:"max_tokens,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
}

type wireChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning_content"`
			ToolCalls []struct {
				Index    int          `json:"index"`
				Function wireFunction `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		Details          struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// Translation

// toWire converts messages to OpenAI's format, in which each tool result is a message of its own. Results
// go before any text beside them, since they must directly follow the calls they answer.
func toWire(msgs []chat.Message) []wireMessage {
	var out []wireMessage
	for _, msg := range msgs {
		var text, thinking []string
		var calls []wireToolCall
		for _, block := range msg.Blocks {
			switch b := block.(type) {
			case chat.Text:
				if b.Text != "" {
					text = append(text, b.Text)
				}
			case chat.Thinking:
				if b.Text != "" {
					thinking = append(thinking, b.Text)
				}
			case chat.ToolUse:
				calls = append(calls, wireToolCall{
					ID:       b.ID,
					Type:     "function",
					Function: wireFunction{Name: b.Name, Args: historyArgs(b.Input)},
				})
			case chat.ToolResult:
				out = append(out, wireMessage{Role: "tool", ToolCallID: b.ID, Content: b.Content})
			}
		}
		if len(text) > 0 || len(thinking) > 0 || len(calls) > 0 {
			out = append(out, wireMessage{
				Role:      string(msg.Role),
				Content:   strings.Join(text, "\n"),
				Reasoning: strings.Join(thinking, "\n"),
				ToolCalls: calls,
			})
		}
	}
	return out
}

// parseArgs converts the arguments the model generated to a tool's input. Servers pass them on unchecked.
// Arguments that aren't JSON become a JSON string holding them: the tool rejects that and the model gets
// to try again, whereas invalid JSON couldn't be stored in the session.
func parseArgs(args string) json.RawMessage {
	if strings.TrimSpace(args) == "" {
		return json.RawMessage("{}") // a call without arguments
	}
	if json.Valid([]byte(args)) {
		return json.RawMessage(args)
	}
	quoted, _ := json.Marshal(args) // a string always marshals
	return quoted
}

// historyArgs returns a past call's input as its arguments string. Chat templates may expect an object and
// fail on anything else, which would make every later request fail, so other input is wrapped in one.
func historyArgs(input json.RawMessage) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(input, &fields) == nil && fields != nil {
		return string(input)
	}
	if !json.Valid(input) {
		input, _ = json.Marshal(string(input))
	}
	wrapped, _ := json.Marshal(map[string]json.RawMessage{"invalid_arguments": input})
	return string(wrapped)
}

func toolDefs(tools []provider.ToolSpec) []wireToolDef {
	var defs []wireToolDef
	for _, t := range tools {
		var d wireToolDef
		d.Type = "function"
		d.Function.Name = t.Name
		d.Function.Description = t.Description
		d.Function.Parameters = t.Schema
		defs = append(defs, d)
	}
	return defs
}

// newCallID returns an ID for a tool call. The server's own aren't used: Loom numbers them from a counter
// that starts over with the server, and a resumed session must not hold two calls with the same ID. Nine
// letters and digits is the one form that Mistral's chat templates accept.
func newCallID() string {
	return rand.Text()[:9]
}

// Streaming

func (c *Client) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	msgs := toWire(req.Messages)
	if req.System != "" {
		msgs = append([]wireMessage{{Role: "system", Content: req.System}}, msgs...)
	}
	maxTokens := c.maxTokens
	if req.MaxTokens > 0 && (maxTokens <= 0 || req.MaxTokens < maxTokens) {
		maxTokens = req.MaxTokens
	}
	body, err := json.Marshal(wireRequest{
		Model:           c.model,
		Messages:        msgs,
		Tools:           toolDefs(req.Tools),
		Stream:          true,
		StreamOptions:   wireStreamOptions{IncludeUsage: true},
		MaxTokens:       maxTokens,
		ReasoningEffort: c.opts.ReasoningEffort,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	resp, err := c.do(ctx, http.MethodPost, "/chat/completions", body)
	if err != nil {
		return nil, err
	}

	events := make(chan provider.Event)
	go func() {
		defer close(events)
		defer resp.Body.Close()
		emit := func(ev provider.Event) bool {
			select {
			case events <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}
		var r response
		err := r.read(resp.Body, emit)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = r.finish(emit)
		}
		if err != nil {
			emit(provider.Event{Kind: provider.EventError, Err: fmt.Errorf("openai: %w", err)})
		}
	}()
	return events, nil
}

// response accumulates a streamed response.
type response struct {
	text, thinking strings.Builder
	calls          []*toolCall
	usage          *provider.Usage
	finishReason   string
}

type toolCall struct {
	index      int
	name, args strings.Builder
}

// errStopped means the request was cancelled while an event was being delivered.
var errStopped = errors.New("stopped")

// read reads the stream to its end, emitting deltas as they arrive. It returns nil only if the server
// marked the response complete, with both a finish reason and the closing [DONE]: anything less may be
// missing part of a tool call.
func (r *response) read(body io.Reader, emit func(provider.Event) bool) error {
	lines := bufio.NewScanner(body)
	lines.Buffer(nil, maxLine)
	for lines.Scan() {
		// Other lines are blank, comments that keep the connection alive, or event names.
		data, ok := bytes.CutPrefix(lines.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if string(data) == "[DONE]" {
			if r.finishReason == "" {
				return errors.New("the stream ended without saying why the response stopped")
			}
			return nil
		}
		var chunk wireChunk
		if err := json.Unmarshal(data, &chunk); err != nil {
			return fmt.Errorf("the server sent an event that can't be read: %w", err)
		}
		if err := r.add(chunk, emit); err != nil {
			return err
		}
	}
	if err := lines.Err(); err != nil {
		return fmt.Errorf("reading the response: %w", err)
	}
	return errors.New("the stream ended before the response was complete")
}

func (r *response) add(chunk wireChunk, emit func(provider.Event) bool) error {
	if present(chunk.Error) {
		return serverError(chunk.Error)
	}
	if u := chunk.Usage; u != nil {
		cached := min(u.Details.CachedTokens, u.PromptTokens)
		r.usage = &provider.Usage{
			InputTokens:     u.PromptTokens - cached, // prompt_tokens includes the cached ones
			CacheReadTokens: cached,
			OutputTokens:    u.CompletionTokens,
		}
	}
	if len(chunk.Choices) == 0 { // e.g. the final chunk, which holds only usage
		return nil
	}
	choice := chunk.Choices[0]
	if t := choice.Delta.Reasoning; t != "" {
		r.thinking.WriteString(t)
		if !emit(provider.Event{Kind: provider.EventThinkingDelta, Text: t}) {
			return errStopped
		}
	}
	if t := choice.Delta.Content; t != "" {
		r.text.WriteString(t)
		if !emit(provider.Event{Kind: provider.EventTextDelta, Text: t}) {
			return errStopped
		}
	}
	// Loom sends each call whole; other servers send it in pieces that share an index.
	for _, d := range choice.Delta.ToolCalls {
		call := r.call(d.Index)
		call.name.WriteString(d.Function.Name)
		call.args.WriteString(d.Function.Args)
	}
	if choice.FinishReason != "" {
		r.finishReason = choice.FinishReason
	}
	return nil
}

// call returns the tool call with the given index, adding it if it is new.
func (r *response) call(index int) *toolCall {
	for _, c := range r.calls {
		if c.index == index {
			return c
		}
	}
	c := &toolCall{index: index}
	r.calls = append(r.calls, c)
	return c
}

// finish emits the complete message as blocks (thinking, text, then tool calls), then usage and done.
func (r *response) finish(emit func(provider.Event) bool) error {
	var stop provider.StopReason
	switch r.finishReason {
	case "stop", "tool_calls":
		stop = provider.StopEndTurn
		if len(r.calls) > 0 {
			stop = provider.StopToolUse
		}
	case "length":
		stop = provider.StopMaxTokens
	case "content_filter":
		stop = provider.StopRefusal
	default:
		// The response may not be whole, so don't risk running its tool calls.
		return fmt.Errorf("the response stopped for an unknown reason, %q", r.finishReason)
	}

	var blocks []chat.Block
	if stop != provider.StopRefusal { // a refusal has no blocks
		if r.thinking.Len() > 0 {
			blocks = append(blocks, chat.Thinking{Text: r.thinking.String()})
		}
		if r.text.Len() > 0 {
			blocks = append(blocks, chat.Text{Text: r.text.String()})
		}
		for _, c := range r.calls {
			if c.name.Len() == 0 {
				// Servers refuse a history holding such a call, so storing it would break the session.
				return errors.New("the model called a tool without naming it")
			}
			blocks = append(blocks, chat.ToolUse{ID: newCallID(), Name: c.name.String(), Input: parseArgs(c.args.String())})
		}
	}
	for _, b := range blocks {
		if !emit(provider.Event{Kind: provider.EventBlock, Block: b}) {
			return errStopped
		}
	}
	if r.usage != nil && !emit(provider.Event{Kind: provider.EventUsage, Usage: r.usage}) {
		return errStopped
	}
	emit(provider.Event{Kind: provider.EventDone, Stop: stop})
	return nil
}
