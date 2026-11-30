package main

import (
	"bytes"
	"errors"
	"testing"
)

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"bogus"},
		{"worker"},
		{"worker", "gc", "extra"},
		{"migrate"},
	} {
		err := run(args, &bytes.Buffer{}, &bytes.Buffer{})
		var u usageError
		if !errors.As(err, &u) {
			t.Errorf("run(%q) = %v, want usage error", args, err)
		}
	}
}

func TestVersion(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"version"}, &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "dev\n" {
		t.Errorf("version output = %q", out.String())
	}
}

func TestMissingConfig(t *testing.T) {
	t.Setenv("DBX_DATABASE_URL", "")
	t.Setenv("DBX_REDIS_URL", "")
	for _, args := range [][]string{{"api"}, {"notify"}, {"migrate", "up"}, {"worker", "all"}} {
		err := run(args, &bytes.Buffer{}, &bytes.Buffer{})
		var u usageError
		if err == nil || errors.As(err, &u) {
			t.Errorf("run(%q) = %v, want config error", args, err)
		}
	}
}
