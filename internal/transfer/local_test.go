package transfer

import (
	"path/filepath"
	"testing"
)

func TestLocalPath(t *testing.T) {
	root := filepath.FromSlash("/home/u/dst")
	for _, tc := range []struct{ remoteRoot, remote, want string }{
		{"/", "/a/b.txt", "a/b.txt"},
		{"/proj", "/proj/a.txt", "a.txt"},
		{"/PROJ", "/proj/sub/a.txt", "sub/a.txt"}, // requested in another case
		{"/Café", "/café/x", "x"},
	} {
		got, err := localPath(root, tc.remoteRoot, tc.remote)
		if err != nil || got != filepath.Join(root, filepath.FromSlash(tc.want)) {
			t.Errorf("localPath(%q, %q) = %q, %v", tc.remoteRoot, tc.remote, got, err)
		}
	}
	for _, tc := range []struct{ remoteRoot, remote string }{
		{"/proj", "/other/a.txt"},
		{"/proj", "/proj"},
		{"/", "/a/../../etc"},
	} {
		if _, err := localPath(root, tc.remoteRoot, tc.remote); err == nil {
			t.Errorf("localPath(%q, %q) accepted", tc.remoteRoot, tc.remote)
		}
	}
}

func TestIgnored(t *testing.T) {
	for name, want := range map[string]bool{
		".DS_Store": true, "Thumbs.db": true, "~$report.docx": true, "a.TMP": true, ".sync-tmp": true,
		"report.docx": false, ".syncignore": false, "tmp": false,
	} {
		if Ignored(name) != want {
			t.Errorf("Ignored(%q) = %v", name, !want)
		}
	}
}
