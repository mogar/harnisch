// Implements provider.Provider for Ollama.
package ollama

import (
	"bytes"
	"context"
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

type Client struct {
	Host string // Ollama host, e.g. "http://localhost:11434"
	// NumCtx is the context window to request, in tokens; 0 leaves it to the server. Ollama's default is
	// small, and when a prompt doesn't fit it silently drops the oldest messages.
	NumCtx int
	HTTP   *http.Client
	name   string
	model  string
}

func New(host, model string) *Client {
	// Start from the default transport to keep its proxy settings and dial and TLS timeouts.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 100 * time.Second
	return &Client{
		Host:  strings.TrimRight(host, "/"),
		name:  "ollama",
		model: model,
		HTTP:  &http.Client{Transport: transport},
	}
}

func (c *Client) Name() string {
	return c.name
}

func (c *Client) Model() string {
	return c.model
}

func (c *Client) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Thinking:          true,
		ToolUse:           true,
		ParallelToolCalls: false,
		PromptCaching:     false,
		EditFormat:        "whole_file", // small models can struggle with exact-match replacement
		Images:            false,
	}
}

// wire types
// Use struct fields instead of maps to ensure JSON key order is deterministic.

type wireFunction struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"arguments"`
}

type wireToolCall struct {
	Function wireFunction `json:"function"`
}

type wireMessage struct {
	Role      string         `json:"role"`
	Content   string         `json:"content"`
	Thinking  string         `json:"thinking,omitempty"`
	ToolName  string         `json:"tool_name,omitempty"`
	ToolCalls []wireToolCall `json:"tool_calls,omitempty"`
}

type wireToolDef struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type wireRequest struct {
	Model    string         `json:"model"`
	Messages []wireMessage  `json:"messages"`
	Tools    []wireToolDef  `json:"tools,omitempty"`
	Stream   bool           `json:"stream"`
	Options  map[string]any `json:"options,omitempty"`
}

type wireChunk struct {
	Message         wireMessage `json:"message"`
	Done            bool        `json:"done"`
	DoneReason      string      `json:"done_reason"` // "stop", or "length" when cut off by the token limit
	PromptEvalCount int         `json:"prompt_eval_count"`
	EvalCount       int         `json:"eval_count"`
}

// Translation

// Flatten canonical model into ollama's format.
// Two lossy conversions:
//   - one flat content string, so multiple text (or thinking) blocks are joined with newlines
//   - tool results are separate messages with the role "tool", identified by name instead of ID
func toWire(msgs []chat.Message) []wireMessage {
	var wireMsgs []wireMessage
	for _, msg := range msgs {
		var text, thinking strings.Builder
		var calls []wireToolCall
		var results []wireMessage

		for _, block := range msg.Blocks {
			switch b := block.(type) {
			case chat.Text:
				appendLine(&text, b.Text)
			case chat.Thinking:
				appendLine(&thinking, b.Text)
			case chat.ToolUse:
				calls = append(calls, wireToolCall{
					Function: wireFunction{
						Name: b.Name,
						Args: b.Input,
					},
				})
			case chat.ToolResult:
				results = append(results, wireMessage{
					Role:     "tool",
					ToolName: b.Name,
					Content:  b.Content,
				})
			}
		}

		if text.Len() > 0 || thinking.Len() > 0 || len(calls) > 0 {
			wireMsgs = append(wireMsgs, wireMessage{
				Role:      string(msg.Role),
				Content:   text.String(),
				Thinking:  thinking.String(),
				ToolCalls: calls,
			})
		}
		wireMsgs = append(wireMsgs, results...)
	}
	return wireMsgs
}

// appendLine appends s to b, separated by a newline from what b already holds.
func appendLine(b *strings.Builder, s string) {
	if s == "" {
		return
	}
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
	b.WriteString(s)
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

// Streaming

func (c *Client) Stream(ctx context.Context, req provider.Request) (<-chan provider.Event, error) {
	msgs := toWire(req.Messages)
	if req.System != "" {
		msgs = append([]wireMessage{{
			Role:    "system",
			Content: req.System,
		}}, msgs...)
	}

	wreq := wireRequest{
		Model:    c.model,
		Messages: msgs,
		Tools:    toolDefs(req.Tools),
		Stream:   true,
	}
	if c.NumCtx > 0 {
		wreq.Options = map[string]any{"num_ctx": c.NumCtx}
	}
	body, err := json.Marshal(wreq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// NewRequestWithContext is what wries cancellation into the transport:
	// cancelling ctx tears down the TCP connection mis-response.
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.Host+"/api/chat", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096)) // limit to 4KB to avoid overwhelming the user with error text
		return nil, fmt.Errorf("request failed: %d: %s", resp.StatusCode, bytes.TrimSpace(b))
	}

	events := make(chan provider.Event)

	// Start a goroutine to read the response and send events.
	go func() {
		defer closeBoth(resp.Body.Close, events)

		dec := json.NewDecoder(resp.Body)
		var callSeq int
		var text, thinking strings.Builder
		var calls []chat.Block

		// finish emits the complete message as blocks (thinking, text, then tool calls), then usage and done.
		finish := func(usage *provider.Usage, doneReason string) {
			var blocks []chat.Block
			if thinking.Len() > 0 {
				blocks = append(blocks, chat.Thinking{Text: thinking.String()})
			}
			if text.Len() > 0 {
				blocks = append(blocks, chat.Text{Text: text.String()})
			}
			blocks = append(blocks, calls...)
			for _, b := range blocks {
				if !send(ctx, events, provider.Event{Kind: provider.EventBlock, Block: b}) {
					return
				}
			}
			if usage != nil && !send(ctx, events, provider.Event{Kind: provider.EventUsage, Usage: usage}) {
				return
			}
			stop := provider.StopEndTurn
			switch {
			case doneReason == "length":
				stop = provider.StopMaxTokens
			case len(calls) > 0:
				stop = provider.StopToolUse
			}
			send(ctx, events, provider.Event{Kind: provider.EventDone, Stop: stop})
		}

		for {
			var chunk wireChunk
			if err := dec.Decode(&chunk); err != nil {
				if ctx.Err() != nil {
					return
				}
				if err == io.EOF {
					// The server closes the stream after the final chunk, so EOF before it means the
					// response was cut off (e.g. the server crashed or ran out of memory).
					err = errors.New("the stream ended before the response was complete")
				}
				send(ctx, events, provider.Event{Kind: provider.EventError, Err: fmt.Errorf("ollama: %w", err)})
				return
			}

			if t := chunk.Message.Thinking; t != "" {
				thinking.WriteString(t)
				if !send(ctx, events, provider.Event{Kind: provider.EventThinkingDelta, Text: t}) {
					return
				}
			}
			if t := chunk.Message.Content; t != "" {
				text.WriteString(t)
				if !send(ctx, events, provider.Event{Kind: provider.EventTextDelta, Text: t}) {
					return
				}
			}
			for _, call := range chunk.Message.ToolCalls {
				callSeq++
				calls = append(calls, chat.ToolUse{
					ID:    fmt.Sprintf("call_%d_%d", callSeq, time.Now().UnixNano()),
					Name:  call.Function.Name,
					Input: call.Function.Args,
				})
			}

			if chunk.Done {
				if w := c.contextWarning(chunk); w != "" {
					if !send(ctx, events, provider.Event{Kind: provider.EventWarning, Text: w}) {
						return
					}
				}
				finish(&provider.Usage{
					InputTokens:  chunk.PromptEvalCount,
					OutputTokens: chunk.EvalCount,
				}, chunk.DoneReason)
				return
			}
		}
	}()

	return events, nil
}

// contextWarning says when a response used nearly all of the context window. Ollama doesn't report
// truncating a prompt, so this is a heuristic: when the window is full, older messages were probably
// dropped. Prompt tokens reused from the server's cache may not be counted, so it can miss.
func (c *Client) contextWarning(chunk wireChunk) string {
	used := chunk.PromptEvalCount + chunk.EvalCount
	if c.NumCtx <= 0 || used*10 < c.NumCtx*9 {
		return ""
	}
	return fmt.Sprintf("this response used %d of the model's %d-token context window; Ollama silently drops the "+
		"oldest messages once it is full (raise -num-ctx if memory allows, or start a new session)", used, c.NumCtx)
}

func send(ctx context.Context, ch chan<- provider.Event, ev provider.Event) bool {
	select {
	case ch <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

func closeBoth(closeBody func() error, ch chan provider.Event) {
	closeBody()
	close(ch)
}
