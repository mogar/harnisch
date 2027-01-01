package permissions

import (
	"path/filepath"
	"strings"
)

// Some paths inside the workspace need approval for every access, however the user has answered
// before.
//
// Protected paths are ones where a write can run code outside the sandbox, the next time the user (or
// their editor) does something ordinary: git runs hooks and config-defined commands (core.hooksPath,
// core.fsmonitor, filter drivers), editors run workspace tasks, direnv runs .envrc. A standing grant
// for writes would let the model plant code there without the user seeing each change.
//
// Secret paths are files that commonly hold credentials. Reading one sends its contents to the model
// provider, and a write can replace credentials that exist nowhere else, so each of either is asked about.

// protectedDirs are directory names that are protected wherever they appear in the workspace.
var protectedDirs = map[string]string{
	".git":          "git runs hooks and commands from its config",
	".vscode":       "the editor can run tasks defined here",
	".idea":         "the editor can run tasks defined here",
	".devcontainer": "dev container setup runs commands defined here",
}

// protectedFiles are file names that are protected wherever they appear in the workspace.
var protectedFiles = map[string]string{
	".envrc":      "direnv runs it",
	".gitmodules": "git fetches and checks out what it names",
}

// ProtectedReason reports why a write to rel, a path relative to the workspace root, must be approved
// every time, or "" if it need not be.
func ProtectedReason(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, p := range parts {
		lower := strings.ToLower(p)
		if why, ok := protectedDirs[lower]; ok {
			return why
		}
		if i == len(parts)-1 {
			if why, ok := protectedFiles[lower]; ok {
				return why
			}
		}
	}
	return ""
}

// secretDirs are directory names whose contents are treated as secret.
var secretDirs = map[string]bool{".ssh": true, ".gnupg": true, ".aws": true, ".kube": true, ".docker": true}

// secretFiles are file names treated as secret.
var secretFiles = map[string]bool{
	".env": true, ".netrc": true, ".npmrc": true, ".pypirc": true, ".pgpass": true, ".git-credentials": true,
	"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
}

// secretExts are file extensions treated as secret: private keys and keystores.
var secretExts = map[string]bool{".pem": true, ".key": true, ".p12": true, ".pfx": true, ".jks": true, ".keystore": true}

// exampleSuffixes mark a .env variant that holds placeholders, not secrets.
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
	switch {
	case !inside:
		return "outside workspace"
	case a.Op == OpWrite && ProtectedReason(rel) != "":
		return "protected: " + ProtectedReason(rel)
	case IsSecret(rel):
		return "may contain secrets"
	}
	return ""
}
