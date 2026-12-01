package main

import (
	"context"
	"errors"
	"io"
	"testing"
)

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{
		"1024": 1024, "500GiB": 500 << 30, "1TiB": 1 << 40, "3 MiB": 3 << 20, "2KiB": 2048,
	} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "-1", "1PB", "x GiB", "99999999999TiB"} {
		if _, err := parseSize(in); err == nil {
			t.Errorf("parseSize(%q) accepted", in)
		}
	}
	for n, want := range map[int64]string{1 << 40: "1 TiB", 1536 << 20: "1.5 GiB", 12: "12 B"} {
		if got := formatSize(n); got != want {
			t.Errorf("formatSize(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"bogus"}, {"user"}, {"user", "show"}, {"job", "gc", "extra"}, {"user", "set-quota", "a@b.c"}} {
		var u usageError
		if err := run(context.Background(), args, io.Discard); !errors.As(err, &u) {
			t.Errorf("run(%q) = %v, want usage error", args, err)
		}
	}
}
