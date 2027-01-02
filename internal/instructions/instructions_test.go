package instructions

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mogar/harnisch/internal/tool"
	"github.com/mogar/harnisch/internal/tuning"
)

// workspace returns a fresh workspace root and a directory outside it.
func workspace(t *testing.T) (*tool.Root, string) {
	t.Helper()
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{ws, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	root, err := tool.NewRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// expectSkipped checks that the workspace's file was not loaded, with a warning containing want.
func expectSkipped(t *testing.T, root *tool.Root, want string) {
	t.Helper()
	ins, warns := Load(Options{Workspace: root})
	if len(ins.Sources) != 0 {
		t.Errorf("loaded %+v, want nothing", ins.Sources)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], want) {
		t.Errorf("warnings = %q, want one containing %q", warns, want)
	}
}

func TestNoFiles(t *testing.T) {
	root, outside := workspace(t)
	ins, warns := Load(Options{Workspace: root, UserFile: filepath.Join(outside, "missing", FileName)})
	if len(ins.Sources) != 0 || len(warns) != 0 {
		t.Fatalf("got %+v, warnings %q; want nothing", ins.Sources, warns)
	}
	if p := ins.Prompt(); p != "" {
		t.Errorf("Prompt() = %q, want empty", p)
	}
}

func TestLoadsWorkspaceFile(t *testing.T) {
	root, _ := workspace(t)
	write(t, filepath.Join(root.Dir(), FileName), "Run go vet.\nUse tabs.")
	ins, warns := Load(Options{Workspace: root})
	if len(warns) != 0 {
		t.Fatalf("warnings: %q", warns)
	}
	if len(ins.Sources) != 1 {
		t.Fatalf("sources = %+v", ins.Sources)
	}
	s := ins.Sources[0]
	if s.Path != FileName || !s.Workspace || s.Lines != 2 || s.Truncated {
		t.Errorf("source = %+v", s)
	}
	p := ins.Prompt()
	for _, want := range []string{"Run go vet.\nUse tabs.\n", `source="AGENTS.md"`, "this workspace's instructions", "</instructions>"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	if got := ins.Summary(); got != "AGENTS.md (2 lines)" {
		t.Errorf("Summary() = %q", got)
	}
}

func TestUserFileComesFirst(t *testing.T) {
	root, outside := workspace(t)
	user := filepath.Join(outside, "harnisch", FileName)
	write(t, user, "USER RULES\n")
	write(t, filepath.Join(root.Dir(), FileName), "PROJECT RULES\n")
	ins, warns := Load(Options{Workspace: root, UserFile: user})
	if len(warns) != 0 || len(ins.Sources) != 2 {
		t.Fatalf("sources %+v, warnings %q", ins.Sources, warns)
	}
	if ins.Sources[0].Workspace || !ins.Sources[1].Workspace {
		t.Errorf("order = %+v, want the user's file first", ins.Sources)
	}
	p := ins.Prompt()
	if strings.Index(p, "USER RULES") > strings.Index(p, "PROJECT RULES") {
		t.Errorf("the workspace's instructions should come last:\n%s", p)
	}
	if !strings.Contains(p, "the user's own instructions") {
		t.Errorf("the user's file isn't labelled:\n%s", p)
	}
}

func TestEmptyFileIsSkipped(t *testing.T) {
	root, _ := workspace(t)
	write(t, filepath.Join(root.Dir(), FileName), " \n\n")
	ins, warns := Load(Options{Workspace: root})
	if len(ins.Sources) != 0 || len(warns) != 0 {
		t.Errorf("got %+v, warnings %q; want nothing", ins.Sources, warns)
	}
}

func TestSymlinkInsideWorkspaceIsFollowed(t *testing.T) {
	root, _ := workspace(t)
	write(t, filepath.Join(root.Dir(), "docs", "agents.md"), "rules\n")
	symlink(t, filepath.Join("docs", "agents.md"), filepath.Join(root.Dir(), FileName))
	ins, warns := Load(Options{Workspace: root})
	if len(warns) != 0 || len(ins.Sources) != 1 || ins.Sources[0].Text != "rules\n" {
		t.Errorf("got %+v, warnings %q", ins.Sources, warns)
	}
}

// A cloned repository's AGENTS.md must not be able to send files from elsewhere to the provider.
func TestSymlinkOutsideWorkspaceIsRefused(t *testing.T) {
	root, outside := workspace(t)
	secret := filepath.Join(outside, "notes.txt")
	write(t, secret, "PRIVATE\n")
	symlink(t, secret, filepath.Join(root.Dir(), FileName))
	expectSkipped(t, root, "outside the workspace")
}

func TestSymlinkToSecretIsRefused(t *testing.T) {
	root, _ := workspace(t)
	write(t, filepath.Join(root.Dir(), ".env"), "API_KEY=x\n")
	symlink(t, ".env", filepath.Join(root.Dir(), FileName))
	expectSkipped(t, root, "may hold secrets")
}

func TestDanglingSymlinkWarns(t *testing.T) {
	root, _ := workspace(t)
	symlink(t, "nowhere.md", filepath.Join(root.Dir(), FileName))
	expectSkipped(t, root, "can't resolve")
}

func TestDirectoryIsRefused(t *testing.T) {
	root, _ := workspace(t)
	if err := os.Mkdir(filepath.Join(root.Dir(), FileName), 0o755); err != nil {
		t.Fatal(err)
	}
	expectSkipped(t, root, "is a directory")
}

// Opening a FIFO for reading blocks until a writer appears; Load must not hang on one.
func TestFIFOIsRefused(t *testing.T) {
	root, _ := workspace(t)
	if err := syscall.Mkfifo(filepath.Join(root.Dir(), FileName), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		expectSkipped(t, root, "")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Load blocked on a FIFO")
	}
}

func TestBinaryIsRefused(t *testing.T) {
	root, _ := workspace(t)
	write(t, filepath.Join(root.Dir(), FileName), "rules\x00\x01")
	expectSkipped(t, root, "isn't a text file")
}

func TestLongFileIsTruncatedAtALine(t *testing.T) {
	root, _ := workspace(t)
	line := strings.Repeat("x", 99) + "\n"
	write(t, filepath.Join(root.Dir(), FileName), strings.Repeat(line, 100)) // 10,000 bytes
	ins, warns := Load(Options{Workspace: root, Limit: 1050})
	if len(ins.Sources) != 1 {
		t.Fatalf("sources = %+v", ins.Sources)
	}
	s := ins.Sources[0]
	if !s.Truncated || s.Text != strings.Repeat(line, 10) || s.Lines != 10 {
		t.Errorf("source = %+v (%d bytes)", s, len(s.Text))
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "longer than 1050 bytes") {
		t.Errorf("warnings = %q", warns)
	}
	if !strings.Contains(ins.Prompt(), "the rest of this file was left out") {
		t.Errorf("the prompt doesn't say the file was cut:\n%s", ins.Prompt())
	}
}

func TestCutKeepsWholeCharacters(t *testing.T) {
	data := strings.Repeat("é", 10) // 2 bytes each, no newlines
	for limit := 1; limit < len(data); limit++ {
		got := cut(data, limit)
		if len(got) != limit/2*2 || !utf8.ValidString(got) {
			t.Errorf("cut(_, %d) = %q", limit, got)
		}
	}
}

func TestLimit(t *testing.T) {
	cases := map[int]int{
		0:         tuning.MaxInstructionBytes, // unknown window
		1000:      tuning.MinInstructionBytes,
		24_576:    24_576 / tuning.InstructionsShare * tuning.ResultBytesPerToken,
		1_000_000: tuning.MaxInstructionBytes,
	}
	for tokens, want := range cases {
		if got := Limit(tokens); got != want {
			t.Errorf("Limit(%d) = %d, want %d", tokens, got, want)
		}
	}
}
