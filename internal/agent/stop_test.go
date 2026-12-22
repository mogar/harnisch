package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/mogar/harnisch/internal/permissions"
	"github.com/mogar/harnisch/internal/tool"
)

// failingTool reads a file inside the workspace (so policy allows it) and fails with err.
type failingTool struct {
	path string
	err  error
}

func (failingTool) Name() string            { return "fail" }
func (failingTool) Description() string     { return "fails" }
func (failingTool) Schema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (f failingTool) Prepare(json.RawMessage) (tool.Call, error) {
	return tool.NewCall(func(context.Context) (string, error) { return "", f.err },
		permissions.Access{Op: permissions.OpRead, Path: f.path}), nil
}

// A tool that runs an agent of its own passes on what stopped that agent: an interrupted permission
// prompt or an audit log that can't be written. The turn stops there instead of asking the model what
// to do next. Any other failure is the model's to handle.
func TestToolErrorsThatStopTheTurn(t *testing.T) {
	cases := []struct {
		name string
		err  error
		stop bool
	}{
		{"interrupted prompt", fmt.Errorf("the subagent stopped: %w", permissions.ErrInterrupted), true},
		{"audit failure", fmt.Errorf("the subagent stopped: %w: disk full", ErrNotAudited), true},
		{"other failure", errors.New("no such thing"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			real, _ := filepath.EvalSymlinks(dir)
			os.WriteFile(filepath.Join(real, "a.txt"), []byte("a"), 0o644)
			responses := []string{toolChunk("fail", map[string]any{}) + chunk("", true)}
			if !c.stop {
				responses = append(responses, chunk("Handled it.", true))
			}
			srv := fakeOllama(t, responses...)
			defer srv.Close()
			a := newTestAgent(t, srv, dir)
			if err := a.Tools.Register(failingTool{path: filepath.Join(real, "a.txt"), err: c.err}); err != nil {
				t.Fatal(err)
			}

			err := a.Turn(context.Background(), "go")
			if c.stop && !errors.Is(err, c.err) {
				t.Errorf("Turn = %v, want it to stop with %v", err, c.err)
			}
			if !c.stop && err != nil {
				t.Errorf("Turn = %v, want the model to see the failure and go on", err)
			}
			// Either way the call has its result, so the history stays valid.
			res := toolResults(t, a, 2)
			if len(res) != 1 || !res[0].IsError {
				t.Errorf("results = %+v", res)
			}
		})
	}
}
