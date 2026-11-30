package dbxpath

import (
	"errors"
	"strings"
	"testing"
)

func TestClean(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "/"},
		{"/", "/"},
		{"a", "/a"},
		{"/a/b/", "/a/b"},
		{"/Docs/Report.txt", "/Docs/Report.txt"},
		// NFD "é" (e + combining acute) becomes NFC.
		{"/café", "/café"},
	} {
		got, err := Clean(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("Clean(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{
		"//a", "/a//b", "/a/./b", "/a/..", "/a\x00b", "/\xff",
		"/" + strings.Repeat("x", 256),
		strings.Repeat("/abc", 1025),
	} {
		if _, err := Clean(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("Clean(%q) err = %v, want ErrInvalid", in, err)
		}
	}
}

func TestParentBaseJoin(t *testing.T) {
	if got := Parent("/a/b/c"); got != "/a/b" {
		t.Errorf("Parent = %q", got)
	}
	if got := Parent("/a"); got != Root {
		t.Errorf("Parent(/a) = %q", got)
	}
	if got := Base("/a/b.txt"); got != "b.txt" {
		t.Errorf("Base = %q", got)
	}
	if got, _ := Join(Root, "x/y"); got != "/x/y" {
		t.Errorf("Join(root) = %q", got)
	}
	if got, _ := Join("/a", "x"); got != "/a/x" {
		t.Errorf("Join = %q", got)
	}
}

func TestIsWithin(t *testing.T) {
	for _, tc := range []struct {
		p, dir string
		want   bool
	}{
		{"/a", "/a", true},
		{"/a/b", "/a", true},
		{"/ab", "/a", false},
		{"/x", Root, true},
	} {
		if got := IsWithin(tc.p, tc.dir); got != tc.want {
			t.Errorf("IsWithin(%q, %q) = %v", tc.p, tc.dir, got)
		}
	}
}

func TestSubtreeRange(t *testing.T) {
	lo, hi := SubtreeRange("/a")
	for _, p := range []string{"/a/b", "/a/b/c", "/a/中"} {
		if !(p >= lo && p < hi) {
			t.Errorf("%q not in [%q, %q)", p, lo, hi)
		}
	}
	for _, p := range []string{"/a", "/ab", "/a.txt", "/a-b", "/b"} {
		if p >= lo && p < hi {
			t.Errorf("%q unexpectedly in [%q, %q)", p, lo, hi)
		}
	}
}
