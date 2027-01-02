package sandbox

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/mogar/harnisch/internal/permissions"
)

// Protected records the workspace's protected paths (see permissions.ProtectedReason) at one moment.
// Those that exist when a command starts are mounted read-only. A path that doesn't exist yet can't be:
// mounting a placeholder would create it on the host, and an empty .git makes tools like go build fail.
// Instead, comparing a scan from before the command with one from after it shows what was created.
type Protected struct {
	paths []string // in the order found
	info  map[string]fs.FileInfo
	links map[string]string // what each symlink points to
}

// skipDirs are not scanned: they hold installed packages, which often ship their own .vscode and the
// like, and a mount on each would stop package managers from replacing them.
var skipDirs = map[string]bool{"node_modules": true}

// Scan finds the workspace's protected paths, at any depth. Where one is a symlink, or a .git file
// naming a git directory elsewhere, what it points to is included if that is inside the workspace;
// outside it, the sandbox doesn't have it at all. Of a git directory by another name, such as a bare
// repository, only permissions.GitDirParts are included. Directories that can't be read are passed over.
func (c Config) Scan() Protected {
	p := Protected{info: make(map[string]fs.FileInfo), links: make(map[string]string)}
	filepath.WalkDir(c.Workspace, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if path == c.Workspace {
			if permissions.IsGitDir(path) {
				c.protectParts(&p, path)
			}
			return nil
		}
		// The name alone isn't enough: .github/workflows is protected, and other directories called workflows
		// aren't.
		if rel, err := filepath.Rel(c.Workspace, path); err != nil || permissions.ProtectedReason(rel) != "" {
			c.protect(&p, path)
			if d.IsDir() {
				return fs.SkipDir // all of it is covered
			}
			return nil
		}
		if d.IsDir() && skipDirs[d.Name()] {
			return fs.SkipDir
		}
		if d.IsDir() && permissions.IsGitDir(path) {
			c.protectParts(&p, path)
		}
		return nil
	})
	return p
}

func (c Config) protect(p *Protected, path string) {
	p.add(path)
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return // a dangling symlink
	}
	if target != path && c.inside(target) {
		p.add(target)
	}
	if !strings.EqualFold(filepath.Base(path), ".git") {
		return
	}
	gitDir := target
	if info, err := os.Stat(target); err != nil {
		return
	} else if info.Mode().IsRegular() {
		if gitDir = pointer(target, "gitdir:"); gitDir == "" {
			return
		}
		c.addGitDir(p, gitDir)
	}
	// A worktree's hooks and config are in the repository it belongs to.
	if common := pointer(filepath.Join(gitDir, "commondir"), ""); common != "" {
		c.addGitDir(p, common)
	}
}

// protectParts adds the parts of a git directory that decide what git runs, in dir and, as for a worktree,
// in the directory its commondir file names. The rest stays writable, since dir may be the workspace
// itself, or hold ordinary files too.
func (c Config) protectParts(p *Protected, dir string) {
	dirs := []string{dir}
	if common := pointer(filepath.Join(dir, "commondir"), ""); common != "" {
		if real, err := filepath.EvalSymlinks(common); err == nil && (real == c.Workspace || c.inside(real)) {
			dirs = append(dirs, real)
		}
	}
	for _, d := range dirs {
		for _, part := range permissions.GitDirParts {
			path := filepath.Join(d, part)
			p.add(path)
			if target, err := filepath.EvalSymlinks(path); err == nil && target != path && c.inside(target) {
				p.add(target)
			}
		}
	}
}

// addGitDir adds a git directory that something else points to. It must look like one, so that a stray
// pointer can't make an ordinary directory read-only.
func (c Config) addGitDir(p *Protected, dir string) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || !c.inside(real) {
		return
	}
	if _, err := os.Stat(filepath.Join(real, "HEAD")); err == nil {
		p.add(real)
	}
}

// pointer reads a small file holding prefix and a path, and returns the path, made absolute relative to
// the file's directory, or "" if the file isn't one.
func pointer(file, prefix string) string {
	info, err := os.Stat(file)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
		return ""
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	rest, ok := strings.CutPrefix(string(data), prefix)
	rest = strings.TrimSpace(rest)
	if !ok || rest == "" {
		return ""
	}
	if !filepath.IsAbs(rest) {
		rest = filepath.Join(filepath.Dir(file), rest)
	}
	return rest
}

// inside reports whether path is strictly below the workspace.
func (c Config) inside(path string) bool {
	rel, err := filepath.Rel(c.Workspace, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

func (p *Protected) add(path string) {
	if _, ok := p.info[path]; ok {
		return
	}
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	p.paths = append(p.paths, path)
	p.info[path] = info
	if info.Mode()&fs.ModeSymlink != 0 {
		p.links[path], _ = os.Readlink(path)
	}
}

// Mounts returns the paths to mount read-only. A symlink can't be mounted over; its target is listed
// separately. Paths inside a directory that is itself mounted are left out, since that covers them.
func (p Protected) Mounts() []string {
	mounted := func(path string) bool {
		info := p.info[path]
		return info != nil && info.Mode()&fs.ModeSymlink == 0
	}
	var out []string
	for _, path := range p.paths {
		covered := false
		for dir := filepath.Dir(path); dir != filepath.Dir(dir) && !covered; dir = filepath.Dir(dir) {
			covered = mounted(dir)
		}
		if mounted(path) && !covered {
			out = append(out, path)
		}
	}
	return out
}

// CreatedSince returns the paths in p that weren't there in before, or that are now a different file.
func (p Protected) CreatedSince(before Protected) []string {
	var out []string
	for _, path := range p.paths {
		now, old := p.info[path], before.info[path]
		// A command can replace a symlink, which isn't mounted over, and the new one may get the same
		// inode number, so compare where they point too.
		if old == nil || !os.SameFile(old, now) || p.links[path] != before.links[path] {
			out = append(out, path)
		}
	}
	return out
}
