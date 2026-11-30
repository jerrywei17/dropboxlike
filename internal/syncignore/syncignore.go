// Package syncignore implements .syncignore files (design.md §7.5): the
// gitignore syntax, applied to namespace paths, case-insensitively so
// every platform reaches the same answer.
//
// Supported: blank lines and "#" comments, "!" negation, "\" escapes,
// patterns anchored to their folder when they contain a "/" (other than a
// trailing one), a trailing "/" matching folders only, and the wildcards
// "*", "?", "[...]" and "**". Later rules win, and rules in a deeper
// folder win over those above it. As in git, nothing under an ignored
// folder can be re-included.
package syncignore

import (
	"bufio"
	"bytes"
	"regexp"
	"strings"
)

// FileName is the name of an ignore file. It is never ignored itself.
const FileName = ".syncignore"

type rule struct {
	re      *regexp.Regexp
	negate  bool
	dirOnly bool
	base    bool // matches the last path element only
}

// Matcher holds the rules of every .syncignore under a root. The zero
// value ignores nothing. It is not safe for concurrent use.
type Matcher struct {
	rules map[string][]rule // folder path_lower ("/" for the root) → rules
	dirs  map[string]bool   // memo of folder decisions
}

// Add parses the content of the .syncignore in folder dir, a clean
// namespace path. Lines that are not valid patterns are skipped.
func (m *Matcher) Add(dir string, content []byte) {
	var rules []rule
	sc := bufio.NewScanner(bytes.NewReader(content))
	for sc.Scan() {
		if r, ok := parseLine(sc.Text()); ok {
			rules = append(rules, r)
		}
	}
	if len(rules) == 0 {
		return
	}
	if m.rules == nil {
		m.rules = map[string][]rule{}
	}
	k := strings.ToLower(dir)
	m.rules[k] = append(m.rules[k], rules...)
	m.dirs = nil
}

// Empty reports whether there are no rules at all.
func (m *Matcher) Empty() bool { return m == nil || len(m.rules) == 0 }

// Ignored reports whether the entry at path (a clean namespace path) is
// ignored, by its own name or because a folder above it is.
func (m *Matcher) Ignored(path string, isDir bool) bool {
	if m.Empty() || path == "/" {
		return false
	}
	p := strings.ToLower(path)
	for i := 1; i < len(p); i++ {
		if p[i] == '/' && m.dirIgnored(p[:i]) {
			return true
		}
	}
	return m.match(p, isDir)
}

// IgnoredHere is Ignored without looking at the folders above path, for
// walks that already skip ignored folders.
func (m *Matcher) IgnoredHere(path string, isDir bool) bool {
	if m.Empty() || path == "/" {
		return false
	}
	return m.match(strings.ToLower(path), isDir)
}

func (m *Matcher) dirIgnored(p string) bool {
	if v, ok := m.dirs[p]; ok {
		return v
	}
	v := m.match(p, true)
	if m.dirs == nil {
		m.dirs = map[string]bool{}
	}
	m.dirs[p] = v
	return v
}

// match applies the rules of every folder above p, shallowest first, so
// the last matching rule of the deepest folder decides.
func (m *Matcher) match(p string, isDir bool) bool {
	name := p[strings.LastIndexByte(p, '/')+1:]
	if name == FileName && !isDir {
		return false
	}
	ignored := false
	check := func(dir string) {
		rules := m.rules[dir]
		if len(rules) == 0 {
			return
		}
		rel := p[1:] // relative to dir, without the leading "/"
		if dir != "/" {
			rel = p[len(dir)+1:]
		}
		for _, r := range rules {
			if r.dirOnly && !isDir {
				continue
			}
			subject := rel
			if r.base {
				subject = name
			}
			if r.re.MatchString(subject) {
				ignored = !r.negate
			}
		}
	}
	check("/")
	for i := 1; i < len(p); i++ {
		if p[i] == '/' {
			check(p[:i])
		}
	}
	return ignored
}

// parseLine turns one line into a rule, following gitignore(5).
func parseLine(line string) (rule, bool) {
	line = strings.TrimSuffix(line, "\r")
	// Trailing spaces are dropped unless escaped.
	for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, "\\ ") {
		line = line[:len(line)-1]
	}
	if line == "" || strings.HasPrefix(line, "#") {
		return rule{}, false
	}
	var r rule
	if strings.HasPrefix(line, "!") {
		r.negate, line = true, line[1:]
	} else if strings.HasPrefix(line, "\\!") || strings.HasPrefix(line, "\\#") {
		line = line[1:]
	}
	if strings.HasSuffix(line, "/") {
		r.dirOnly, line = true, strings.TrimRight(line, "/")
	}
	if line == "" {
		return rule{}, false
	}
	anchored := strings.Contains(line, "/")
	line = strings.TrimPrefix(line, "/")
	if line == "" {
		return rule{}, false
	}
	r.base = !anchored
	expr, ok := translate(strings.ToLower(line))
	if !ok {
		return rule{}, false
	}
	re, err := regexp.Compile("^" + expr + "$")
	if err != nil {
		return rule{}, false
	}
	r.re = re
	return r, true
}

// translate converts a glob to a regular expression: "*" and "?" stay
// within one path element, "**" spans elements.
func translate(g string) (string, bool) {
	var b strings.Builder
	segs := strings.Split(g, "/")
	for i, seg := range segs {
		last := i == len(segs)-1
		if seg == "**" {
			switch {
			case len(segs) == 1:
				b.WriteString(".*")
			case last:
				b.WriteString(".*") // "a/**": everything inside a
			default:
				b.WriteString("(?:.*/)?") // "**/" or "a/**/b": zero or more folders
			}
			continue
		}
		if err := globSeg(&b, seg); err {
			return "", false
		}
		if !last {
			b.WriteByte('/')
		}
	}
	return b.String(), true
}

// globSeg writes one path element's pattern; it reports malformed input.
func globSeg(b *strings.Builder, seg string) bool {
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch c {
		case '*':
			for i+1 < len(seg) && seg[i+1] == '*' {
				i++ // "a**b" behaves like "a*b"
			}
			b.WriteString("[^/]*")
		case '?':
			b.WriteString("[^/]")
		case '\\':
			if i+1 == len(seg) {
				return true
			}
			i++
			b.WriteString(regexp.QuoteMeta(seg[i : i+1]))
		case '[':
			j := i + 1
			if j < len(seg) && (seg[j] == '!' || seg[j] == '^') {
				j++
			}
			if j < len(seg) && seg[j] == ']' {
				j++
			}
			for j < len(seg) && seg[j] != ']' {
				j++
			}
			if j >= len(seg) {
				b.WriteString(`\[`) // no closing bracket: literal
				continue
			}
			class := seg[i+1 : j]
			b.WriteByte('[')
			if strings.HasPrefix(class, "!") || strings.HasPrefix(class, "^") {
				b.WriteByte('^')
				class = class[1:]
			}
			b.WriteString(strings.ReplaceAll(strings.ReplaceAll(class, `\`, `\\`), "[", `\[`))
			b.WriteByte(']')
			i = j
		default:
			b.WriteString(regexp.QuoteMeta(seg[i : i+1])) // byte by byte keeps UTF-8 intact
		}
	}
	return false
}
