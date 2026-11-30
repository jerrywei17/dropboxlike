// Package dbxpath defines the canonical form of paths inside a namespace
// (design.md §5.3): NFC, starting with "/", no trailing "/", "/" is the root.
// Client and server both use it so they agree on uniqueness.
package dbxpath

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Root is the namespace root. It has no row in the files table.
const Root = "/"

const (
	MaxPathBytes = 4096
	MaxNameBytes = 255
)

// ErrInvalid wraps every validation error returned by Clean.
var ErrInvalid = errors.New("invalid path")

// Clean validates p and returns its canonical form. A missing leading "/"
// and a trailing "/" are tolerated; empty, "." and ".." components, NUL and
// invalid UTF-8 are rejected.
func Clean(p string) (string, error) {
	if !utf8.ValidString(p) {
		return "", fmt.Errorf("%w: not valid UTF-8", ErrInvalid)
	}
	p = norm.NFC.String(p)
	p = strings.TrimSuffix(p, "/")
	if p == "" {
		return Root, nil
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if len(p) > MaxPathBytes {
		return "", fmt.Errorf("%w: longer than %d bytes", ErrInvalid, MaxPathBytes)
	}
	for _, name := range strings.Split(p[1:], "/") {
		switch {
		case name == "":
			return "", fmt.Errorf("%w: empty component", ErrInvalid)
		case name == "." || name == "..":
			return "", fmt.Errorf("%w: %q component", ErrInvalid, name)
		case len(name) > MaxNameBytes:
			return "", fmt.Errorf("%w: component longer than %d bytes", ErrInvalid, MaxNameBytes)
		case strings.ContainsRune(name, 0):
			return "", fmt.Errorf("%w: contains NUL", ErrInvalid)
		}
	}
	return p, nil
}

// Lower is the case-insensitive key used for uniqueness (files.path_lower).
// p must already be clean.
func Lower(p string) string { return strings.ToLower(p) }

// Parent returns the parent of a clean path; the parent of a top-level
// entry and of the root is Root.
func Parent(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i <= 0 {
		return Root
	}
	return p[:i]
}

// Base returns the last component of a clean path ("" for the root).
func Base(p string) string { return p[strings.LastIndexByte(p, '/')+1:] }

// Join appends a relative, slash-separated path to a clean directory and
// cleans the result.
func Join(dir, rel string) (string, error) {
	if dir == Root {
		return Clean("/" + rel)
	}
	return Clean(dir + "/" + rel)
}

// IsWithin reports whether p is dir itself or below it. Both must be clean
// and compared in the same case (use Lower for case-insensitive checks).
func IsWithin(p, dir string) bool {
	if dir == Root {
		return true
	}
	return p == dir || strings.HasPrefix(p, dir+"/")
}

// SubtreeRange returns the half-open byte-order range [lo, hi) holding all
// strict descendants of dir. It relies on '0' being the byte after '/'.
func SubtreeRange(dir string) (lo, hi string) {
	if dir == Root {
		return "/", "0"
	}
	return dir + "/", dir + "0"
}
