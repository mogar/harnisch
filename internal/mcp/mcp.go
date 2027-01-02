// Package mcp is a client for Model Context Protocol servers that run as sandboxed programs and talk over
// stdin and stdout. It is the only package that imports the MCP SDK.
//
// It uses only a server's tools and its instructions. Everything a server sends is untrusted: this package
// bounds its size and checks its form, and the caller decides what the model may see (after the user has
// reviewed it) and which calls may run. The client advertises no capabilities, so a server can't ask for
// the workspace's location, completions from the model, or input from the user.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mogar/harnisch/internal/sandbox"
	"github.com/mogar/harnisch/internal/tuning"
)

const (
	// maxMessageBytes is the largest message accepted from a server. It leaves room for a screenshot,
	// whose data is dropped; text is cut to the tool result limit later.
	maxMessageBytes = 8 * 1024 * 1024
	// maxPages is the most pages of a tool list read, since a server could send them for ever.
	maxPages = 20
	// cancelGrace is how long a server may take to let go of a call that was cancelled or timed out,
	// before it is taken to be stuck and killed.
	cancelGrace = 2 * time.Second
	// StartTimeout is how long a server may take to start and list its tools.
	StartTimeout = 30 * time.Second
	// legacyVersion is the last protocol version that starts with a handshake.
	legacyVersion = "2025-11-25"
)

// probeTimeout is how long a server may take to answer before it is tried again as an older one. It is a
// variable for tests.
var probeTimeout = StartTimeout / 3

// maxToolName is the longest full tool name that every provider accepts.
const maxToolName = 64

var toolName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// FullName returns the name the model calls a server's tool by. Server names have no underscores (see
// config.MCPServer), so two different tools can't share one.
func FullName(server, tool string) string { return "mcp__" + server + "__" + tool }

// Tool is a tool a server offers.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"` // a JSON Schema object, with its keys sorted
}

// Definition is what a server says about itself that the model would see.
type Definition struct {
	Instructions string
	Tools        []Tool // sorted by name
	// Skipped says which tools, or instructions, were left out because they can't be used, and why. The
	// names in it are the server's: escape them to show them.
	Skipped []string
}

// Server is a connection to a running server.
type Server struct {
	proc *sandbox.Process
	sess *sdk.ClientSession
	def  Definition

	mu     sync.Mutex
	broken bool // the connection failed, though the program may still run
}

// Start launches the server called name, connects to it and reads its definition.
func Start(ctx context.Context, name string, launch sandbox.Server) (*Server, error) {
	ctx, cancel := context.WithTimeout(ctx, StartTimeout)
	defer cancel()
	// The SDK asks for the current protocol first, and falls back to the older handshake when that is
	// refused. Some older servers ignore the question instead, so if it goes unanswered, try a fresh
	// process with the handshake alone.
	probe, cancelProbe := context.WithTimeout(ctx, probeTimeout)
	defer cancelProbe()
	s, err := connect(probe, name, launch, "")
	if err != nil && probe.Err() != nil && ctx.Err() == nil {
		s, err = connect(ctx, name, launch, legacyVersion)
	}
	return s, err
}

func connect(ctx context.Context, name string, launch sandbox.Server, version string) (*Server, error) {
	proc, err := launch.Start()
	if err != nil {
		return nil, err
	}
	s := &Server{proc: proc}
	// Don't count on the SDK to return when a server doesn't read or answer: killing it ends the
	// connection, and with it every wait.
	stop := context.AfterFunc(ctx, proc.Kill)
	client := sdk.NewClient(&sdk.Implementation{Name: "harnisch", Version: "1"}, &sdk.ClientOptions{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Capabilities: &sdk.ClientCapabilities{}, // not nil, which would advertise the workspace ("roots")
	})
	s.sess, err = client.Connect(ctx, &sdk.IOTransport{Reader: proc.Stdout, Writer: proc.Stdin, MaxLineLength: maxMessageBytes},
		&sdk.ClientSessionOptions{ProtocolVersion: version})
	if err == nil {
		err = s.define(ctx, name)
	}
	if !stop() && err == nil {
		err = ctx.Err() // it was killed just as it finished
	}
	if err != nil {
		s.Close()
		if ctx.Err() != nil {
			err = errors.New("it didn't answer in time")
		}
		out := proc.Stderr()
		if why := sandbox.Blocked(out); why != nil {
			return nil, fmt.Errorf("%w (%s)", why, out)
		}
		if out != "" {
			err = fmt.Errorf("%w; it wrote: %s", err, out)
		}
		return nil, err
	}
	return s, nil
}

// define reads the server's instructions and tools, leaving out what can't be used.
func (s *Server) define(ctx context.Context, name string) error {
	skip := func(format string, args ...any) { s.def.Skipped = append(s.def.Skipped, fmt.Sprintf(format, args...)) }

	if init := s.sess.InitializeResult(); init != nil {
		s.def.Instructions = strings.TrimSpace(strings.ToValidUTF8(init.Instructions, "\ufffd"))
	}
	if n := len(s.def.Instructions); n > tuning.MCPInstructionBytes {
		skip("its instructions: %d bytes is over the limit of %d", n, tuning.MCPInstructionBytes)
		s.def.Instructions = ""
	}
	seen := make(map[string]bool)
	params := &sdk.ListToolsParams{}
	for page := 1; ; page++ {
		res, err := s.sess.ListTools(ctx, params)
		if err != nil {
			return fmt.Errorf("listing its tools: %w", err)
		}
		for _, t := range res.Tools {
			if t == nil {
				continue
			}
			tool, err := check(name, t)
			switch {
			case err != nil:
				skip("tool %q: %v", clip(t.Name), err)
			case seen[t.Name]:
				return fmt.Errorf("it lists tool %q twice", t.Name)
			case len(s.def.Tools) == tuning.MCPMaxTools:
				return fmt.Errorf("it offers more than %d tools", tuning.MCPMaxTools)
			default:
				seen[t.Name] = true
				s.def.Tools = append(s.def.Tools, tool)
			}
			if len(s.def.Skipped) > tuning.MCPMaxTools {
				return errors.New("too many of its tools can't be used")
			}
		}
		if res.NextCursor == "" {
			break
		}
		if page == maxPages {
			return errors.New("its list of tools doesn't end")
		}
		params = &sdk.ListToolsParams{Cursor: res.NextCursor}
	}
	slices.SortFunc(s.def.Tools, func(a, b Tool) int { return strings.Compare(a.Name, b.Name) })
	return nil
}

// clip shortens a name for a message.
func clip(s string) string {
	if r := []rune(s); len(r) > maxToolName {
		return string(r[:maxToolName]) + "..."
	}
	return s
}

// check converts a tool, refusing one that a provider would reject: that would fail every request, not
// just the calls of this tool.
func check(server string, t *sdk.Tool) (Tool, error) {
	if !toolName.MatchString(t.Name) {
		return Tool{}, errors.New("its name may only hold letters, digits, _ and -")
	}
	if n := len(FullName(server, t.Name)); n > maxToolName {
		return Tool{}, fmt.Errorf("its name is too long: %s is %d characters, and the most is %d", FullName(server, t.Name), n, maxToolName)
	}
	schema, ok := t.InputSchema.(map[string]any)
	if !ok || schema["type"] != "object" {
		return Tool{}, errors.New(`its input schema's type must be "object"`)
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		if _, ok := schema[key]; ok {
			return Tool{}, fmt.Errorf("its input schema has %s at the top level, which providers refuse", key)
		}
	}
	if ref := remoteRef(schema); ref != "" {
		return Tool{}, fmt.Errorf("its input schema refers to another document, %q", clip(ref))
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(schema); err != nil {
		return Tool{}, err
	}
	out := Tool{
		Name:        t.Name,
		Description: strings.TrimSpace(strings.ToValidUTF8(t.Description, "\ufffd")),
		Schema:      json.RawMessage(bytes.TrimSpace(b.Bytes())),
	}
	if n := len(out.Description) + len(out.Schema); n > tuning.MCPDefinitionBytes {
		return Tool{}, fmt.Errorf("its definition is %d bytes, over the limit of %d", n, tuning.MCPDefinitionBytes)
	}
	return out, nil
}

// remoteRef returns a reference in a schema to something outside it, or "".
func remoteRef(v any) string {
	switch v := v.(type) {
	case map[string]any:
		for key, val := range v {
			if s, ok := val.(string); ok && (key == "$ref" || key == "$dynamicRef") && !strings.HasPrefix(s, "#") {
				return s
			}
			if r := remoteRef(val); r != "" {
				return r
			}
		}
	case []any:
		for _, val := range v {
			if r := remoteRef(val); r != "" {
				return r
			}
		}
	}
	return ""
}

// Definition returns what the server said about itself when it started. Later changes are ignored.
func (s *Server) Definition() Definition { return s.def }

// Stderr returns the end of what the server has written to stderr. Escape it to show it.
func (s *Server) Stderr() string { return s.proc.Stderr() }

// Alive reports whether the server can still be called.
func (s *Server) Alive() bool {
	select {
	case <-s.proc.Done():
		return false
	default:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.broken
}

// fail marks the connection as unusable and stops the program.
func (s *Server) fail() {
	s.mu.Lock()
	s.broken = true
	s.mu.Unlock()
	s.proc.Kill()
}

// ErrStopped reports that the server stopped during a call, which may or may not have taken effect.
var ErrStopped = errors.New("the server stopped during the call, which may or may not have taken effect; check before repeating it")

// Call calls a tool with args, a JSON object, and returns the text of its result. failed means the tool
// itself reported an error, which the text describes. The error wraps context.Canceled only if ctx was
// cancelled: the agent takes that to mean the user interrupted the turn.
func (s *Server) Call(ctx context.Context, tool string, args json.RawMessage, timeout time.Duration) (text string, failed bool, err error) {
	if !s.Alive() {
		return "", false, ErrStopped
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type reply struct {
		res *sdk.CallToolResult
		err error
	}
	replies := make(chan reply, 1)
	go func() {
		res, err := s.sess.CallTool(tctx, &sdk.CallToolParams{Name: tool, Arguments: args})
		replies <- reply{res, err}
	}()
	var r reply
	select {
	case r = <-replies:
	case <-tctx.Done():
		// The SDK tells the server to drop the call, which can block if the server doesn't read.
		select {
		case r = <-replies:
		case <-time.After(cancelGrace):
			s.fail()
			r.err = tctx.Err()
		}
	}

	var refused *jsonrpc.Error
	switch {
	case r.err == nil && r.res == nil:
		return "", false, errors.New("the server sent an empty reply")
	case r.err == nil && r.res.NeedsInput():
		return "", false, errors.New("the tool asked for input from the user, which the harness doesn't support")
	case r.err == nil:
		return resultText(r.res), r.res.IsError, nil
	case ctx.Err() != nil:
		return "", false, ctx.Err()
	case tctx.Err() != nil:
		return "", false, fmt.Errorf("no answer within %s; the call may still take effect, so check before repeating it", timeout)
	case errors.As(r.err, &refused):
		return "", false, fmt.Errorf("the server refused the call: %s", refused.Message)
	default:
		// The connection is no longer usable, e.g. because of an oversized or malformed message. %v,
		// so that a cancellation inside the SDK isn't taken for the user's.
		s.fail()
		return "", false, fmt.Errorf("%w (%v)", ErrStopped, r.err)
	}
}

// resultText returns a result as text. Only text goes to the model: anything else is replaced by a note,
// and links are never followed.
func resultText(res *sdk.CallToolResult) string {
	var parts []string
	hasText := false
	for _, c := range res.Content {
		switch c := c.(type) {
		case *sdk.TextContent:
			hasText = true
			parts = append(parts, c.Text)
		case *sdk.ImageContent:
			parts = append(parts, "[an image was left out: only text can be shown]")
		case *sdk.AudioContent:
			parts = append(parts, "[audio was left out: only text can be shown]")
		case *sdk.ResourceLink:
			parts = append(parts, fmt.Sprintf("[a link to %q, which was not followed]", c.URI))
		case *sdk.EmbeddedResource:
			if c.Resource != nil && c.Resource.Text != "" {
				hasText = true
				parts = append(parts, c.Resource.Text)
			} else {
				parts = append(parts, "[an embedded file was left out: only text can be shown]")
			}
		}
	}
	if !hasText && res.StructuredContent != nil {
		if b, err := json.Marshal(res.StructuredContent); err == nil {
			parts = append(parts, string(b))
		}
	}
	if len(parts) == 0 {
		return "[the tool returned nothing]"
	}
	return strings.ToValidUTF8(strings.Join(parts, "\n"), "\ufffd")
}

// Close stops the server.
func (s *Server) Close() {
	s.proc.Close()
	if s.sess != nil {
		s.sess.Close() // can't block: the program has gone
	}
}
