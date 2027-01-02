package permissions

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Some paths inside the workspace need approval for every access, however the user has answered
// before.
//
// Protected paths are ones where a write can run code outside the sandbox, the next time the user (or
// their editor) does something ordinary: git runs hooks and config-defined commands (core.hooksPath,
// core.fsmonitor, filter drivers), editors run workspace tasks, direnv runs .envrc. Others direct a later
// agent, this one included: AGENTS.md goes in the system prompt. A standing grant for writes would let the
// model plant code or instructions there without the user seeing each change.
//
// Secret paths are files that commonly hold credentials. Reading one sends its contents to the model
// provider, and a write can replace credentials that exist nowhere else, so each of either is asked about.

// protectedDirs are directory names that are protected wherever they appear in the workspace.
var protectedDirs = map[string]string{
	".git":          "git runs hooks and commands from its config",
	".vscode":       "the editor can run tasks defined here",
	".idea":         "the editor can run tasks defined here",
	".devcontainer": "dev container setup runs commands defined here",
	".husky":        "git hooks run from here",
	".claude":       "Claude Code takes instructions and runs hooks from here",
}

// protectedFiles are file names that are protected wherever they appear in the workspace.
var protectedFiles = map[string]string{
	".envrc":      "direnv runs it",
	".gitmodules": "git fetches and checks out what it names",
	"agents.md":   "agents, this one included, take it as standing instructions",
}

// protectedExts are extensions of files that are protected wherever they appear in the workspace.
var protectedExts = map[string]string{".code-workspace": "the editor can run tasks defined here"}

// ProtectedReason reports why a write to rel, a path relative to the workspace root, must be approved
// every time, or "" if it need not be.
func ProtectedReason(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, p := range parts {
		lower := strings.ToLower(p)
		if why, ok := protectedDirs[lower]; ok {
			return why
		}
		if lower == "workflows" && i > 0 && strings.EqualFold(parts[i-1], ".github") {
			return "GitHub runs the workflows defined here"
		}
		if i == len(parts)-1 {
			if why, ok := protectedFiles[lower]; ok {
				return why
			}
			if why, ok := protectedExts[filepath.Ext(lower)]; ok {
				return why
			}
		}
	}
	return ""
}

// GitDirParts are the parts of a git directory that decide what git runs: its config and hooks, and the
// files that say where those are.
var GitDirParts = []string{"HEAD", "config", "config.worktree", "commondir", "hooks"}

const gitDirReason = "git takes this directory for a repository, and runs hooks and commands from its config"

// IsGitDir reports whether git would take dir for a repository's git directory, whatever its name: running
// any git command in or below a bare repository uses its config, with no .git in sight. Git also checks
// what the files hold; this doesn't, so as not to depend on reading them just as git does.
func IsGitDir(dir string) bool {
	return gitLayout(func(name string) bool { return exists(filepath.Join(dir, name)) })
}

// gitLayout reports whether a directory with these entries is laid out as a git directory.
func gitLayout(has func(name string) bool) bool {
	return has("HEAD") && (has("commondir") || (has("objects") && has("refs")))
}

// exists reports whether there is anything at path, even a dangling symlink, which may come to point at
// something later.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// writeProtected is ProtectedReason for a write in ws, and also covers what depends on the files there: a
// write to one of GitDirParts in a git directory, or one that would turn a directory into a git directory.
func writeProtected(ws Workspace, rel string) string {
	if why := ProtectedReason(rel); why != "" {
		return why
	}
	// The workspace's instructions are loaded through a symlink too, and the write is to what it points to.
	if real, err := filepath.EvalSymlinks(filepath.Join(ws.Dir(), "AGENTS.md")); err == nil && real == filepath.Join(ws.Dir(), rel) {
		return protectedFiles["agents.md"]
	}
	dir := ws.Dir()
	for _, name := range strings.Split(filepath.ToSlash(rel), "/") {
		is := func(other string) bool { return strings.EqualFold(name, other) }
		if IsGitDir(dir) {
			if slices.ContainsFunc(GitDirParts, is) {
				return gitDirReason
			}
		} else if gitLayout(func(n string) bool { return is(n) || exists(filepath.Join(dir, n)) }) {
			return gitDirReason
		}
		dir = filepath.Join(dir, name)
	}
	return ""
}

// secretDirs are directory names whose contents are treated as secret.
var secretDirs = map[string]bool{".ssh": true, ".gnupg": true, ".aws": true, ".kube": true, ".docker": true}

// secretFiles are file names treated as secret.
var secretFiles = map[string]bool{
	".env": true, ".netrc": true, ".npmrc": true, ".pypirc": true, ".pgpass": true, ".git-credentials": true,
	".envrc": true, "credentials.json": true, "secrets.yaml": true, "secrets.yml": true,
	"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
}

// secretExts are file extensions treated as secret: private keys, keystores, and files of settings that
// usually include passwords.
var secretExts = map[string]bool{".env": true, ".tfvars": true, ".pem": true, ".key": true, ".p12": true, ".pfx": true, ".jks": true, ".keystore": true}

// exampleSuffixes mark a .env variant that holds placeholders, not secrets: .env.example, or example.env.
var exampleSuffixes = []string{".example", ".sample", ".template", ".dist"}

// IsSecret reports whether rel, a path relative to the workspace root, is likely to hold credentials.
func IsSecret(rel string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for _, p := range parts[:len(parts)-1] {
		if secretDirs[strings.ToLower(p)] {
			return true
		}
	}
	name := strings.ToLower(parts[len(parts)-1])
	if slices.ContainsFunc(exampleSuffixes, func(s string) bool { return name == s[1:]+".env" }) {
		return false
	}
	if strings.HasSuffix(name, ".tfvars.json") {
		return true
	}
	if secretFiles[name] || secretExts[filepath.Ext(name)] {
		return true
	}
	if strings.HasPrefix(name, ".env.") {
		for _, s := range exampleSuffixes {
			if strings.HasSuffix(name, s) {
				return false
			}
		}
		return true
	}
	return false
}

// relTo returns path relative to the workspace root, if it lies inside the workspace.
func relTo(ws Workspace, path string) (string, bool) {
	if path == "" || !ws.Contains(path) {
		return "", false
	}
	rel, err := filepath.Rel(ws.Dir(), path)
	if err != nil {
		return "", false
	}
	return rel, true
}

// Note describes why an access needs the user's attention, for display in a prompt: it lies outside
// the workspace, is protected, or may hold secrets. It is "" for an ordinary access.
func Note(ws Workspace, a Access) string {
	if a.Path == "" || ws == nil {
		return ""
	}
	rel, inside := relTo(ws, a.Path)
	if inside && a.Op == OpWrite {
		if why := writeProtected(ws, rel); why != "" {
			return "protected: " + why
		}
	}
	switch {
	case !inside:
		return "outside workspace"
	case IsSecret(rel):
		return "may contain secrets"
	}
	return ""
}
