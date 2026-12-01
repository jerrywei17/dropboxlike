package main

import "testing"

func TestParseRate(t *testing.T) {
	for in, want := range map[string]int64{
		"0": 0, "5MB": 5 << 20, "500kb": 500 << 10, "1.5M": 3 << 19, "2048": 2048, "1G/s": 1 << 30, " 64 KB ": 64 << 10,
	} {
		if got, err := parseRate(in); err != nil || got != want {
			t.Errorf("parseRate(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "fast", "-1MB", "100", "5TB"} {
		if _, err := parseRate(in); err == nil {
			t.Errorf("parseRate(%q) accepted", in)
		}
	}
}
