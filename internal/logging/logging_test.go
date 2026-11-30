package logging

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestJSONUsesCloudLoggingKeys(t *testing.T) {
	tests := []struct {
		want string
	}{
		{want: "INFO"},
		{want: "WARNING"},
		{want: "ERROR"},
	}
	for _, tt := range tests {
		var buf bytes.Buffer
		l, err := New(&buf, "json", "debug")
		if err != nil {
			t.Fatal(err)
		}
		switch tt.want {
		case "INFO":
			l.Info("hello", "file_id", "f1")
		case "WARNING":
			l.Warn("hello")
		case "ERROR":
			l.Error("hello")
		}
		var rec map[string]any
		if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
			t.Fatalf("invalid json %q: %v", buf.String(), err)
		}
		if rec["severity"] != tt.want {
			t.Errorf("severity = %v, want %s", rec["severity"], tt.want)
		}
		if rec["message"] != "hello" {
			t.Errorf("message = %v, want hello", rec["message"])
		}
		if _, ok := rec["level"]; ok {
			t.Errorf("unexpected level key in %v", rec)
		}
	}
}

func TestLevelFilters(t *testing.T) {
	var buf bytes.Buffer
	l, err := New(&buf, "json", "warn")
	if err != nil {
		t.Fatal(err)
	}
	l.Info("dropped")
	if buf.Len() != 0 {
		t.Fatalf("info logged at warn level: %q", buf.String())
	}
}

func TestRejectsUnknownSettings(t *testing.T) {
	if _, err := New(&bytes.Buffer{}, "xml", "info"); err == nil {
		t.Error("want error for unknown format")
	}
	if _, err := New(&bytes.Buffer{}, "json", "loud"); err == nil {
		t.Error("want error for unknown level")
	}
}
