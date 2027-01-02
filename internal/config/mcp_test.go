package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMCPServer(t *testing.T) {
	cfg := load(t, `
[mcp.servers.solidcraft]
command = "/opt/solidcraft/cli"
args = ["mcp"]
mounts = ["/srv/parts"]
write_dir = "models"
env_from = ["LICENCE"]
`)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	s := cfg.MCP.Servers["solidcraft"]
	if !cfg.MCP.Enabled || s.Command != "/opt/solidcraft/cli" || s.Network || s.Timeout() != 5*time.Minute {
		t.Errorf("mcp = %+v", cfg.MCP)
	}
	// What -show-config prints can be used as a settings file.
	text, err := cfg.TOML()
	if err != nil {
		t.Fatal(err)
	}
	if again := load(t, text); again.MCP.Servers["solidcraft"].WriteDir != "models" {
		t.Errorf("round trip lost the server:\n%s", text)
	}
}

func TestMCPServerProblems(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.Mkdir(filepath.Join(home, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	ok := MCPServer{Command: "/opt/x", Mounts: []string{home + "/app"}, WriteDir: "a/b"}
	for name, tc := range map[string]struct {
		server string
		edit   func(*MCPServer)
		want   string
	}{
		"fine":              {"a-1", func(*MCPServer) {}, ""},
		"underscore":        {"a_b", func(*MCPServer) {}, "a name is"},
		"long name":         {strings.Repeat("a", 21), func(*MCPServer) {}, "a name is"},
		"relative command":  {"a", func(s *MCPServer) { s.Command = "x" }, "absolute"},
		"no command":        {"a", func(s *MCPServer) { s.Command = "" }, "absolute"},
		"relative mount":    {"a", func(s *MCPServer) { s.Mounts = []string{"x"} }, "absolute"},
		"home":              {"a", func(s *MCPServer) { s.Mounts = []string{home + "/"} }, "home directory"},
		"root":              {"a", func(s *MCPServer) { s.Mounts = []string{"/"} }, "home directory"},
		"whole workspace":   {"a", func(s *MCPServer) { s.WriteDir = "./" }, "not the whole workspace"},
		"outside":           {"a", func(s *MCPServer) { s.WriteDir = "../x" }, "inside the workspace"},
		"absolute":          {"a", func(s *MCPServer) { s.WriteDir = "/x" }, "inside the workspace"},
		"network and write": {"a", func(s *MCPServer) { s.Network = true }, "can't be combined"},
		"env value":         {"a", func(s *MCPServer) { s.EnvFrom = []string{"sk-123"} }, "not values"},
		"timeout":           {"a", func(s *MCPServer) { s.TimeoutSeconds = -1 }, "timeout_seconds"},
	} {
		s := ok
		tc.edit(&s)
		cfg := Default()
		cfg.MCP.Servers = map[string]MCPServer{tc.server: s}
		err := cfg.Validate()
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "sk-123") {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestListWhereOneValueBelongs(t *testing.T) {
	for file, want := range map[string]string{
		"[mcp.servers.cad]\ncommand = [\"/opt/x\"]":   "command needs a quoted string, but the value is a list",
		"[mcp.servers.cad]\nwrite_dir = [\"models\"]": "write_dir needs a quoted string",
		"[openai]\napi_key_env = [\"KEY\"]":           "api_key_env needs a quoted string",
	} {
		if got := loadErr(t, file); !strings.Contains(got, want) {
			t.Errorf("%s:\ngot  %s\nwant %s", file, got, want)
		}
	}
}
