package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSecrets(t *testing.T) {
	c := workspace(t, map[string]string{
		".env": "", ".env.example": "", "main.go": "", "a/b/server.key": "", "node_modules/p/.npmrc": "",
		".ssh/config": "", ".ssh/deep/id_rsa": "", "venv.key/lib.py": "", // a directory's own name doesn't matter
		"real.txt": "", "creds/x": "", "link/": "", "locked/.env": "", ".git/server.pem": "",
	})
	symlink(t, c, "../real.txt", "link/.env")           // a secret by the link's name
	symlink(t, c, "../creds", "link/.aws")              // a directory of them
	symlink(t, c, "../.ssh/config", "link/.netrc")      // inside a directory that is hidden anyway
	symlink(t, c, "../a/b/server.key", "link/same.key") // found twice
	symlink(t, c, "/etc/hosts", "link/.npmrc")          // not in the sandbox
	symlink(t, c, "missing", "link/.pgpass")
	locked := filepath.Join(c.Workspace, "locked")
	os.Chmod(locked, 0)
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	found, err := c.secrets()
	if err != nil {
		t.Fatal(err)
	}
	var files, dirs []string
	for _, h := range found {
		if h.Dir {
			dirs = append(dirs, h.Path)
		} else {
			files = append(files, h.Path)
		}
	}
	check(t, "files", rel(c, files), ".env", "a/b/server.key", "node_modules/p/.npmrc", "real.txt", ".git/server.pem")
	want := []string{".ssh", "creds"}
	if os.Getuid() == 0 { // root can read it, so its contents are found instead
		t.Skip("running as root: unreadable directories can't be tested")
	}
	check(t, "dirs", rel(c, dirs), append(want, "locked")...)
}

func TestSecretsFailsIfWorkspaceIsUnreadable(t *testing.T) {
	c := Config{Workspace: filepath.Join(t.TempDir(), "missing")}
	if _, err := c.secrets(); err == nil {
		t.Error("no error, so a command would run with nothing hidden")
	}
}
