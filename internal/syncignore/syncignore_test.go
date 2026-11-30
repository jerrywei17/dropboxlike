package syncignore

import "testing"

func TestIgnored(t *testing.T) {
	var m Matcher
	m.Add("/", []byte(`
# comment
*.log
!keep.log
build/
/root-only.txt
docs/*.pdf
**/cache
a/**/z
secret\#1
[Tt]emp?
node_modules
`+"trailing\\ \n"))
	m.Add("/proj", []byte("*.o\n!important.log\n/local\n"))
	m.Add("/proj/sub", []byte("*.log\n"))

	cases := []struct {
		path string
		dir  bool
		want bool
	}{
		{"/x.log", false, true},
		{"/deep/er/x.LOG", false, true}, // case-insensitive, any depth
		{"/keep.log", false, false},     // negated
		{"/build", true, true},
		{"/build", false, false}, // trailing slash: folders only
		{"/build/out.bin", false, true},
		{"/a/build/out.bin", false, true},
		{"/root-only.txt", false, true},
		{"/x/root-only.txt", false, false}, // anchored
		{"/docs/a.pdf", false, true},
		{"/docs/x/a.pdf", false, false}, // * stays within one element
		{"/cache", true, true},
		{"/p/q/cache", true, true},
		{"/a/z", false, true},
		{"/a/b/c/z", false, true},
		{"/secret#1", false, true},
		{"/trailing ", false, true},
		{"/temp1", false, true},
		{"/Temp2", false, true},
		{"/temp", false, false},
		{"/x/node_modules/pkg/index.js", false, true},
		{"/proj/a.o", false, true},
		{"/a.o", false, false},                // rule of /proj only
		{"/proj/important.log", false, false}, // deeper folder wins
		{"/proj/sub/important.log", false, true},
		{"/proj/local", true, true},
		{"/proj/x/local", true, false},
		{"/.syncignore", false, false},
		{"/build/.syncignore", false, true}, // under an ignored folder
		{"/", true, false},
	}
	for _, c := range cases {
		if got := m.Ignored(c.path, c.dir); got != c.want {
			t.Errorf("Ignored(%q, dir=%v) = %v, want %v", c.path, c.dir, got, c.want)
		}
	}
}

func TestNoReinclusionUnderIgnoredFolder(t *testing.T) {
	var m Matcher
	m.Add("/", []byte("logs/\n!logs/keep.txt\n"))
	if !m.Ignored("/logs/keep.txt", false) {
		t.Error("an entry under an ignored folder was re-included")
	}
	if m.IgnoredHere("/logs/keep.txt", false) {
		t.Error("IgnoredHere should only look at the entry's own name")
	}
}

func TestEmpty(t *testing.T) {
	var m Matcher
	m.Add("/", []byte("# nothing\n\n!\n/\n"))
	if !m.Empty() || m.Ignored("/x", false) {
		t.Error("matcher without rules ignores something")
	}
	var nilM *Matcher
	if nilM.Ignored("/x", false) {
		t.Error("nil matcher ignores something")
	}
}

func TestUnicode(t *testing.T) {
	var m Matcher
	m.Add("/", []byte("草稿*\n報告?.docx\n"))
	for _, p := range []string{"/草稿一", "/a/草稿", "/報告一.docx"} {
		if !m.Ignored(p, false) {
			t.Errorf("%s not ignored", p)
		}
	}
	if m.Ignored("/報告一二.docx", false) {
		t.Error("? matched two characters")
	}
}
