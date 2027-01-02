package mcp

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mogar/harnisch/internal/mcp/mcptest"
	"github.com/mogar/harnisch/internal/sandbox"
)

func TestMain(m *testing.M) {
	mcptest.Main()
	os.Exit(m.Run())
}

func startServer(t *testing.T, launch sandbox.Server) *Server {
	t.Helper()
	s, err := Start(t.Context(), "test", launch)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func call(t *testing.T, s *Server, tool string, args any) (string, bool, error) {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return s.Call(t.Context(), tool, b, 20*time.Second)
}

func TestStartAndCall(t *testing.T) {
	s := startServer(t, mcptest.Launch(t, ""))
	d := s.Definition()
	if d.Instructions != "Use echo first." || len(d.Tools) != 9 || d.Tools[0].Name != "crash" || len(d.Skipped) != 0 {
		t.Errorf("definition = %+v", d)
	}
	if text, failed, err := call(t, s, "echo", map[string]any{"text": "hi <b>"}); text != "hi <b> (call 1)" || failed || err != nil {
		t.Errorf("echo = %q, %v, %v", text, failed, err)
	}
	if text, failed, err := call(t, s, "fail", nil); !strings.HasPrefix(text, "it \x1b[31mbroke") || !failed || err != nil {
		t.Errorf("fail = %q, %v, %v", text, failed, err)
	}
	if _, _, err := call(t, s, "refuse", nil); err == nil || !strings.Contains(err.Error(), "no thanks") {
		t.Errorf("refuse: %v", err)
	}
	// Links aren't followed, and only text gets through.
	if text, _, err := call(t, s, "picture", nil); err != nil || strings.Contains(text, "AAAA") || !strings.Contains(text, "image was left out") || !strings.Contains(text, "not followed") {
		t.Errorf("picture = %q, %v", text, err)
	}
	if !s.Alive() {
		t.Error("the server should have survived all that")
	}
}

// The server sees nothing of the machine beyond its mounts, its home and its write directory.
func TestServerIsConfined(t *testing.T) {
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	dir := filepath.Join(ws, "models")
	for name, body := range map[string]string{
		".env": "TOKEN=outer", "main.go": "x", "models/part": "ok", "models/.env": "TOKEN=inner", "models/.git/config": "c",
	} {
		p := filepath.Join(ws, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	t.Setenv("HARNISCH_TEST_KEY", "sk-secret")
	launch := mcptest.Launch(t, "")
	launch.WriteDir = dir
	launch.Env["GIVEN"] = "passed-on"
	s := startServer(t, launch)

	home, _ := os.UserHomeDir()
	paths := []string{ws + "/.env", ws + "/main.go", dir + "/part", dir + "/.env", home + "/.bashrc", "/etc/shadow"}
	text, _, err := call(t, s, "look", map[string]any{"paths": strings.Join(paths, ":"), "dial": l.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		ws + "/.env: exists=false", ws + "/main.go: exists=false", dir + `/part: exists=true data="ok"`, home + "/.bashrc: exists=false",
		"/etc/shadow: exists=false", "GIVEN=passed-on", "dial=false",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in:\n%s", want, text)
		}
	}
	for _, bad := range []string{"inner", "outer", "sk-secret"} {
		if strings.Contains(text, bad) {
			t.Errorf("the server saw %q:\n%s", bad, text)
		}
	}

	for path, ok := range map[string]bool{
		dir + "/new.step": true, dir + "/.git/hooks/post-commit": false, dir + "/.env": false, ws + "/main.go": false,
	} {
		before, _ := os.ReadFile(path)
		call(t, s, "write", map[string]any{"path": path, "text": "written"})
		after, _ := os.ReadFile(path)
		if wrote := string(before) != string(after); wrote != ok {
			t.Errorf("writing %s: changed the file = %v, want %v", path, wrote, ok)
		}
	}
}

// Values from the environment must not be readable by other users of the machine.
func TestEnvironmentStaysOffTheCommandLine(t *testing.T) {
	launch := mcptest.Launch(t, "")
	secret := rand.Text() // random, so that nothing else can hold it
	launch.Env["GIVEN"] = secret
	startServer(t, launch)
	lines, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range lines {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), secret) {
			t.Errorf("%s holds the value", f)
		}
	}
}

func TestUnusableToolsAreSkipped(t *testing.T) {
	d := startServer(t, mcptest.Launch(t, "bad-tools")).Definition()
	if len(d.Tools) != 9 || len(d.Skipped) != 6 {
		t.Errorf("%d tools, skipped %q", len(d.Tools), d.Skipped)
	}
}

func TestStartFailures(t *testing.T) {
	launch := mcptest.Launch(t, "exit")
	if _, err := Start(t.Context(), "test", launch); err == nil || !strings.Contains(err.Error(), "licence") {
		t.Errorf("a server that exits: %v", err)
	}
	if _, err := Start(t.Context(), "test", mcptest.Launch(t, "endless")); err == nil || !strings.Contains(err.Error(), "doesn't end") {
		t.Errorf("endless tools: %v", err)
	}
	launch = mcptest.Launch(t, "")
	launch.Bwrap = "/nonexistent/bwrap"
	if _, err := Start(t.Context(), "test", launch); err == nil {
		t.Error("started without a sandbox")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := Start(ctx, "test", mcptest.Launch(t, "mute")); err == nil || !strings.Contains(err.Error(), "in time") {
		t.Errorf("mute server: %v", err)
	}
}

func TestOldServerThatIgnoresTheProbe(t *testing.T) {
	old := probeTimeout
	probeTimeout = time.Second
	defer func() { probeTimeout = old }()
	s := startServer(t, mcptest.Launch(t, "silent-discover"))
	if text, _, err := call(t, s, "echo", map[string]any{"text": "a"}); err != nil || text != "a (call 1)" {
		t.Errorf("echo = %q, %v", text, err)
	}
}

func TestCallsThatGoWrong(t *testing.T) {
	for _, tool := range []string{"crash", "flood"} {
		s := startServer(t, mcptest.Launch(t, ""))
		_, _, err := call(t, s, tool, nil)
		if !errors.Is(err, ErrStopped) || errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v", tool, err)
		}
		if len(err.Error()) > 1000 {
			t.Errorf("%s: an error of %d bytes", tool, len(err.Error()))
		}
		if s.Alive() {
			t.Errorf("%s: still alive", tool)
		}
		if _, _, err := call(t, s, "echo", nil); !errors.Is(err, ErrStopped) {
			t.Errorf("call after %s: %v", tool, err)
		}
	}

	s := startServer(t, mcptest.Launch(t, ""))
	_, _, err := s.Call(t.Context(), "hang", json.RawMessage("{}"), 100*time.Millisecond)
	if err == nil || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "no answer within") {
		t.Errorf("timeout: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, _, err := s.Call(ctx, "hang", json.RawMessage("{}"), time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	// Neither stops the server, which may hold unsaved work.
	if text, _, err := call(t, s, "echo", map[string]any{"text": "a"}); err != nil {
		t.Errorf("after a cancelled call: %q, %v", text, err)
	}
}

func TestCloseLeavesNothingRunning(t *testing.T) {
	s := startServer(t, mcptest.Launch(t, ""))
	s.Close()
	select {
	case <-s.proc.Done():
	default:
		t.Error("still running")
	}
	s.Close() // again is harmless
}

func TestArguments(t *testing.T) {
	compact, pretty, err := Arguments(json.RawMessage(` {"b": [1.50, {"x": null}], "a": "<&>\u202e", "n": 12345678901234567890} `))
	if err != nil || string(compact) != `{"b":[1.50,{"x":null}],"a":"<&>`+"\u202e"+`","n":12345678901234567890}` {
		t.Errorf("compact = %s, %v", compact, err)
	}
	if !strings.Contains(pretty, "\n  \"a\": \"<&>") {
		t.Errorf("indented = %s", pretty)
	}
	for _, none := range []string{"", "null"} {
		if c, shown, err := Arguments(json.RawMessage(none)); err != nil || string(c) != "{}" || shown != "{}" {
			t.Errorf("input %q = %s, %v", none, c, err)
		}
	}
	for _, bad := range []string{
		`[]`, `"x"`, `{`, `{"a":1`, `{"a":[1}`, `{} {}`, `{"a":1,"a":2}`, `{"x":{"path":"a","p\u0061th":"b"}}`,
		`{"a":"` + strings.Repeat("x", MaxArgumentBytes) + `"}`,
	} {
		if c, _, err := Arguments(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %.40s as %.40s", bad, c)
		}
	}
}
