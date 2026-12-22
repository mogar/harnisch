// Implements provider.Provider for Anthropic's Messages API, using the official Go SDK.
//
// The SDK is confined to this package: everything outside it sees only chat and provider types, so the
// SDK can be replaced by a raw HTTP client without touching the loop.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"

	"github.com/mogar/harnisch/internal/chat"
	"github.com/mogar/harnisch/internal/provider"
)

// Name identifies this provider in chat.Message.Provider. Blocks whose Raw only this provider can
// interpret (thinking signatures, fallback markers) are replayed only on messages carrying this name.
const Name = "anthropic"

const (
	DefaultModel     = "claude-opus-5-5"
	defaultMaxTokens = 64000 // streaming, so no HTTP timeout concern; leave the model room
	defaultRetries   = 4     // SDK retries 408/409/429/5xx and connection errors, honouring retry-after
)

// Options configures the adapter. The zero value is usable.
type Options struct {
	// Effort is the output_config effort level: "low", "medium", "high", "xhigh" or "max".
	// Empty uses the model's default (medium on Claude Opus 5.5).
	Effort string
	// DisableFallbacks turns off server-side refusal fallbacks. With fallbacks on, a request the model
	// declines is re-served by a fallback model within the same call.
	DisableFallbacks bool
	// ClientOptions are passed to the SDK client, e.g. option.WithBaseURL in tests. By default the SDK
	// resolves credentials itself (ANTHROPIC_API_KEY, then ANTHROPIC_AUTH_TOKEN, then `ant auth` profiles).
	ClientOptions []option.RequestOption
}

type Client struct {
	client sdk.Client
	model  string
	opts   Options
	// The model's limits, from LoadLimits; 0 if not looked up.
	maxInput  int
	maxOutput int
}

func New(model string, opts Options) *Client {
	if model == "" {
		model = DefaultModel
	}
	// Tracing is off explicitly, rather than left to whatever OpenTelemetry provider or environment
	// variables the process happens to have: spans can carry the conversation. ClientOptions come after,
	// so a caller can still turn it on.
	clientOpts := append([]option.RequestOption{
		option.WithMaxRetries(defaultRetries),
		option.WithoutOpenTelemetry(),
	}, opts.ClientOptions...)
	return &Client{
		client: sdk.NewClient(clientOpts...),
		model:  model,
		opts:   opts,
	}
}

// LoadLimits looks up the model's context window and output limit with the Models API. Call it before
// the first request; until then the window is unknown and responses may use defaultMaxTokens.
func (c *Client) LoadLimits(ctx context.Context) error {
	info, err := c.client.Models.Get(ctx, c.model, sdk.ModelGetParams{})
	if err != nil {
		return fmt.Errorf("looking up model %s: %w", c.model, err)
	}
	c.maxInput = int(info.MaxInputTokens)
	c.maxOutput = int(info.MaxTokens)
	return nil
}

func (c *Client) Name() string  { return Name }
func (c *Client) Model() string { return c.model }

func (c *Client) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Thinking:          true,
		ToolUse:           true,
		ParallelToolCalls: true,
		PromptCaching:     true,
		EditFormat:        "find_replace",
		Images:            true,
		MaxInputTokens:    c.maxInput,
	}
}

// Request assembly

func (c *Client) params(req provider.Request) (sdk.BetaMessageNewParams, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = defaultMaxTokens
	}
	if c.maxOutput > 0 {
		maxTokens = min(maxTokens, c.maxOutput)
	}

	tools, err := toolParams(req.Tools)
	if err != nil {
		return sdk.BetaMessageNewParams{}, err
	}

	p := sdk.BetaMessageNewParams{
		Model:     sdk.Model(c.model),
		MaxTokens: int64(maxTokens),
		Messages:  toParams(req.Messages),
		Tools:     tools,
		Thinking: sdk.BetaThinkingConfigParamUnion{OfAdaptive: &sdk.BetaThinkingConfigAdaptiveParam{
			// The default on current models is "omitted" (empty thinking text), which looks like a stall
			// while the model thinks. Summaries cost nothing extra.
			Display: sdk.BetaThinkingConfigAdaptiveDisplaySummarized,
		}},
		// Automatic caching: a breakpoint on the last cacheable block that moves forward as the
		// conversation grows. Together with the explicit breakpoint below it uses 2 of the 4 slots.
		CacheControl: sdk.NewBetaCacheControlEphemeralParam(),
	}

	// Explicit breakpoint at the end of the static prefix (tools, then system). It survives any change
	// in the message history. The prefix must be byte-stable: no timestamps or counters in System.
	switch {
	case req.System != "":
		p.System = []sdk.BetaTextBlockParam{{Text: req.System, CacheControl: sdk.NewBetaCacheControlEphemeralParam()}}
	case len(tools) > 0:
		tools[len(tools)-1].OfTool.CacheControl = sdk.NewBetaCacheControlEphemeralParam()
	}

	if c.opts.Effort != "" {
		p.OutputConfig = sdk.BetaOutputConfigParam{Effort: sdk.BetaOutputConfigEffort(c.opts.Effort)}
	}
	if !c.opts.DisableFallbacks {
		p.Fallbacks = sdk.BetaFallbacksParamOfDefault()
		p.Betas = append(p.Betas, sdk.AnthropicBetaServerSideFallback2026_07_01)
	}
	return p, nil
}

// toolParams converts tool specs. Order is preserved: the registry already sorts by name, which keeps
// the cached prefix stable.
func toolParams(specs []provider.ToolSpec) ([]sdk.BetaToolUnionParam, error) {
	tools := make([]sdk.BetaToolUnionParam, 0, len(specs))
	for _, s := range specs {
		schema, err := inputSchema(s.Schema)
		if err != nil {
			return nil, fmt.Errorf("tool %s: %w", s.Name, err)
		}
		t := sdk.BetaToolParam{
			Name:        s.Name,
			InputSchema: schema,
		}
		if s.Description != "" {
			t.Description = sdk.String(s.Description)
		}
		tools = append(tools, sdk.BetaToolUnionParam{OfTool: &t})
	}
	return tools, nil
}

// inputSchema maps a JSON Schema object onto the SDK's schema param. Keys other than type,
// properties and required are passed through unchanged. encoding/json sorts map keys, so the
// serialization is deterministic.
func inputSchema(raw json.RawMessage) (sdk.BetaToolInputSchemaParam, error) {
	var schema sdk.BetaToolInputSchemaParam
	if len(raw) == 0 {
		return schema, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return schema, fmt.Errorf("invalid input schema: %w", err)
	}
	if t, ok := m["type"]; ok && t != "object" {
		return schema, fmt.Errorf("input schema type must be \"object\", got %v", t)
	}
	schema.Properties = m["properties"]
	if req, ok := m["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				schema.Required = append(schema.Required, s)
			}
		}
	}
	for k, v := range m {
		switch k {
		case "type", "properties", "required":
		default:
			if schema.ExtraFields == nil {
				schema.ExtraFields = make(map[string]any)
			}
			schema.ExtraFields[k] = v
		}
	}
	return schema, nil
}

// toParams renders the canonical conversation in Anthropic's wire form.
//
// Lossy rules, applied only here so stored sessions are never rewritten:
//   - thinking and opaque blocks are replayed verbatim from Raw if this provider produced them, and
//     dropped otherwise (another provider's thinking has no signature and would be rejected). Thinking
//     from a different Claude model is still sent: the API drops, unbilled, blocks the model can't read.
//   - empty text blocks are dropped (the API rejects them).
//
// History is never edited, only rendered: thinking signatures bind the exact prefix before them.
func toParams(msgs []chat.Message) []sdk.BetaMessageParam {
	out := make([]sdk.BetaMessageParam, 0, len(msgs))
	for _, m := range msgs {
		ours := m.Provider == Name
		var blocks []sdk.BetaContentBlockParamUnion
		for _, b := range m.Blocks {
			switch b := b.(type) {
			case chat.Text:
				if b.Text != "" {
					blocks = append(blocks, sdk.NewBetaTextBlock(b.Text))
				}
			case chat.Thinking:
				if ours && len(b.Raw) > 0 {
					blocks = append(blocks, rawBlock(b.Raw))
				}
			case chat.Opaque:
				if b.Provider == Name && len(b.Raw) > 0 {
					blocks = append(blocks, rawBlock(b.Raw))
				}
			case chat.ToolUse:
				input := b.Input
				// A call cut off by max_tokens can hold invalid JSON; it was never run, and sending it
				// back verbatim would fail every later request.
				if len(input) == 0 || string(input) == "null" || !json.Valid(input) {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, sdk.NewBetaToolUseBlock(b.ID, input, b.Name))
			case chat.ToolResult:
				content := b.Content
				if content == "" {
					content = "(no output)"
				}
				blocks = append(blocks, sdk.NewBetaToolResultBlock(b.ID, content, b.IsError))
			}
		}
		if len(blocks) == 0 {
			continue
		}
		if m.Role == chat.RoleAssistant {
			out = append(out, sdk.BetaMessageParam{OfAssistant: &sdk.BetaAssistantMessageParam{Content: blocks}})
		} else {
			out = append(out, sdk.NewBetaUserMessage(blocks...))
		}
	}
	return out
}

// rawBlock sends a block exactly as the API returned it, the same way the SDK's own ToParam does.
func rawBlock(raw json.RawMessage) sdk.BetaContentBlockParamUnion {
	return param.Override[sdk.BetaContentBlockParamUnion](raw)
}

// Response translation

// fromContent converts a finished message's content to canonical blocks.
//
// After a mid-stream fallback, thinking, tool_use and unknown model-internal blocks that precede the
// last fallback marker belong to the declined attempt: they must not be echoed back, and the tool calls
// must not run. Text before the marker is kept (it was shown to the user and the fallback model
// continues from it), and the marker itself is kept in place because the API validates the thinking
// around it by its position.
func fromContent(content []sdk.BetaContentBlockUnion) []chat.Block {
	lastFallback := -1
	for i, b := range content {
		if b.Type == "fallback" {
			lastFallback = i
		}
	}

	var blocks []chat.Block
	for i, b := range content {
		declined := i < lastFallback
		raw := json.RawMessage(b.RawJSON())
		switch b.Type {
		case "text":
			if b.Text != "" {
				blocks = append(blocks, chat.Text{Text: b.Text})
			}
		case "thinking", "redacted_thinking":
			if !declined {
				blocks = append(blocks, chat.Thinking{Text: b.Thinking, Raw: raw})
			}
		case "tool_use":
			if !declined {
				blocks = append(blocks, chat.ToolUse{ID: b.ID, Name: b.Name, Input: b.Input})
			}
		case "fallback":
			blocks = append(blocks, chat.Opaque{Provider: Name, Type: b.Type, Raw: raw})
		default:
			if !declined {
				blocks = append(blocks, chat.Opaque{Provider: Name, Type: b.Type, Raw: raw})
			}
		}
	}
	return blocks
}

func stopReason(r sdk.BetaStopReason) provider.StopReason {
	switch r {
	case sdk.BetaStopReasonEndTurn, sdk.BetaStopReasonStopSequence:
		return provider.StopEndTurn
	case sdk.BetaStopReasonToolUse:
		return provider.StopToolUse
	case sdk.BetaStopReasonMaxTokens:
		return provider.StopMaxTokens
	case sdk.BetaStopReasonModelContextWindowExceeded:
		return provider.StopContextWindow
	case sdk.BetaStopReasonRefusal:
		return provider.StopRefusal
	default:
		return provider.StopOther
	}
}

// Streaming

func (c *Client) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	params, err := c.params(req)
	if err != nil {
		return nil, err
	}

	// The SDK ties the HTTP request to ctx, so cancelling it tears down the stream.
	stream := c.client.Beta.Messages.NewStreaming(ctx, params)
	events := make(chan provider.Event)

	go func() {
		defer close(events)
		defer stream.Close()

		var msg sdk.BetaMessage
		for stream.Next() {
			ev := stream.Current()
			if err := msg.Accumulate(ev); err != nil {
				send(ctx, events, provider.Event{Kind: provider.EventError, Err: fmt.Errorf("failed to accumulate stream: %w", err)})
				return
			}
			if ev.Type != "content_block_delta" {
				continue
			}
			switch ev.Delta.Type {
			case "text_delta":
				if !send(ctx, events, provider.Event{Kind: provider.EventTextDelta, Text: ev.Delta.Text}) {
					return
				}
			case "thinking_delta":
				if !send(ctx, events, provider.Event{Kind: provider.EventThinkingDelta, Text: ev.Delta.Thinking}) {
					return
				}
			}
		}
		if err := stream.Err(); err != nil {
			if ctx.Err() == nil {
				send(ctx, events, provider.Event{Kind: provider.EventError, Err: streamError(err)})
			}
			return
		}

		stop := stopReason(msg.StopReason)
		// A refusal's partial output must be discarded, not treated as a complete answer.
		if stop != provider.StopRefusal {
			for _, b := range fromContent(msg.Content) {
				if !send(ctx, events, provider.Event{Kind: provider.EventBlock, Block: b}) {
					return
				}
			}
		}

		// Top-level usage covers the attempt that produced the message; with a fallback, earlier
		// attempts are itemised in usage.iterations (not yet accounted for here).
		if !send(ctx, events, provider.Event{Kind: provider.EventUsage, Usage: &provider.Usage{
			InputTokens:      int(msg.Usage.InputTokens),
			OutputTokens:     int(msg.Usage.OutputTokens),
			CacheReadTokens:  int(msg.Usage.CacheReadInputTokens),
			CacheWriteTokens: int(msg.Usage.CacheCreationInputTokens),
		}}) {
			return
		}

		done := provider.Event{Kind: provider.EventDone, Stop: stop, Model: string(msg.Model)}
		if stop == provider.StopRefusal {
			done.Text = refusalDetail(msg.StopDetails)
		}
		send(ctx, events, done)
	}()

	return events, nil
}

// streamError wraps a failed request's error, marking one for a prompt too long for the context window
// as provider.ErrContextWindow. The API gives that case no error code, only a message.
func streamError(err error) error {
	var apiErr *sdk.Error
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(apiErr.Message), "prompt is too long") {
		return fmt.Errorf("%w: anthropic: %s", provider.ErrContextWindow, apiErr.Message)
	}
	return fmt.Errorf("anthropic stream: %w", err)
}

func refusalDetail(d sdk.BetaRefusalStopDetails) string {
	var parts []string
	if d.Category != "" {
		parts = append(parts, "category "+string(d.Category))
	}
	if d.Explanation != "" {
		parts = append(parts, d.Explanation)
	}
	return strings.Join(parts, ": ")
}

func send(ctx context.Context, ch chan<- provider.Event, ev provider.Event) bool {
	select {
	case ch <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}
