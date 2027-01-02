package tool

import (
	"bufio"
	"bytes"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/mogar/harnisch/internal/paths"
	"github.com/mogar/harnisch/internal/safefile"
)

// gitignore decides which paths a search skips, following .gitignore files the way git does: each
// directory's .gitignore applies beneath it, a later or deeper rule overrides an earlier one, "!"
// re-includes, a trailing "/" matches only directories, and a pattern containing "/" is anchored to
// its .gitignore's directory. The workspace's .git/info/exclude applies too. Global excludes
// (core.excludesFile) are not read: that would mean consulting git config, which the model can write.
//
// Rules are compiled once per directory and cached, so one value should serve one search.
type gitignore struct {
	top   string                  // no .gitignore above this directory is consulted
	rules map[string][]ignoreRule // by directory; nil entries mean "no rules"
}

type ignoreRule struct {
	re      *regexp.Regexp // matches a slash-separated path relative to the rule's directory
	negate  bool
	dirOnly bool
}

func newGitignore(top string) *gitignore {
	return &gitignore{top: top, rules: make(map[string][]ignoreRule)}
}

// ignored reports whether path, below g.top, is ignored.
func (g *gitignore) ignored(path string, isDir bool) bool {
	rel, ok := paths.Rel(g.top, path)
	if !ok || rel == "." {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	ignored := false
	dir := g.top
	for i := range parts {
		sub := strings.Join(parts[i:], "/") // path relative to dir
		for _, r := range g.dirRules(dir) {
			if (!r.dirOnly || isDir) && r.re.MatchString(sub) {
				ignored = !r.negate
			}
		}
		dir = filepath.Join(dir, parts[i])
	}
	return ignored
}

// dirRules returns the rules that apply beneath dir from its own ignore files.
func (g *gitignore) dirRules(dir string) []ignoreRule {
	if rules, ok := g.rules[dir]; ok {
		return rules
	}
	var rules []ignoreRule
	if dir == g.top {
		rules = append(rules, readIgnoreFile(filepath.Join(dir, ".git", "info", "exclude"))...)
	}
	rules = append(rules, readIgnoreFile(filepath.Join(dir, ".gitignore"))...)
	g.rules[dir] = rules
	return rules
}

func readIgnoreFile(path string) []ignoreRule {
	data, err := safefile.Read(path, maxGrepFileBytes)
	if err != nil {
		return nil
	}
	var rules []ignoreRule
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if r, ok := parseIgnoreLine(sc.Text()); ok {
			rules = append(rules, r)
		}
	}
	return rules
}

func parseIgnoreLine(line string) (ignoreRule, bool) {
	line = strings.TrimRight(strings.TrimSuffix(line, "\r"), " ")
	if line == "" || line[0] == '#' {
		return ignoreRule{}, false
	}
	var r ignoreRule
	switch {
	case line[0] == '!':
		r.negate = true
		line = line[1:]
	case strings.HasPrefix(line, `\!`), strings.HasPrefix(line, `\#`):
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly = true
		line = strings.TrimRight(line, "/")
	}
	if line == "" {
		return ignoreRule{}, false
	}
	// A pattern with a slash anywhere but the end is relative to its .gitignore's directory; one
	// without matches a name at any depth.
	prefix := "^(?:.*/)?"
	if strings.Contains(line, "/") {
		prefix = "^"
		line = strings.TrimPrefix(line, "/")
	}
	re, err := regexp.Compile(prefix + globToRegexp(line) + "$")
	if err != nil {
		return ignoreRule{}, false
	}
	r.re = re
	return r, true
}

// globToRegexp translates a gitignore glob: "*" and "?" stay within one path component, "[...]" is a
// character class, and "**" as a whole component matches any number of components.
func globToRegexp(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' && (i == 0 || p[i-1] == '/') {
				switch {
				case i+2 == len(p): // trailing "**": everything
					b.WriteString(".*")
					i++
					continue
				case p[i+2] == '/': // "**/": zero or more directories
					b.WriteString("(?:.*/)?")
					i += 2
					continue
				}
			}
			b.WriteString("[^/]*")
		case '?':
			b.WriteString("[^/]")
		case '[':
			j := i + 1
			if j < len(p) && (p[j] == '!' || p[j] == '^') {
				j++
			}
			if j < len(p) && p[j] == ']' {
				j++
			}
			for j < len(p) && p[j] != ']' {
				j++
			}
			if j >= len(p) {
				b.WriteString(`\[`)
				continue
			}
			class := p[i+1 : j]
			if class[0] == '!' {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i = j
		case '\\':
			if i+1 < len(p) {
				i++
				b.WriteString(regexp.QuoteMeta(p[i : i+1]))
			}
		default:
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
		}
	}
	return b.String()
}
