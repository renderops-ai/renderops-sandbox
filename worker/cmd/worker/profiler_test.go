package main

import "testing"

func TestProfilerAddrOnlyLoopback(t *testing.T) {
	for v, want := range map[string]string{
		"127.0.0.1:6060": "127.0.0.1:6060",
		"127.0.0.2:7000": "127.0.0.2:7000",
		"[::1]:6060":     "[::1]:6060",
	} {
		got, err := profilerAddr(v)
		if err != nil || got != want {
			t.Errorf("profilerAddr(%q) = %q, %v; want %q", v, got, err, want)
		}
	}
	// Anything that could listen beyond the server itself is refused.
	for _, v := range []string{
		"0.0.0.0:6060", ":6060", "10.0.0.10:6060", "[::]:6060", "localhost:6060",
		"127.0.0.1", "127.0.0.1:0", "127.0.0.1:abc", "127.0.0.1:70000",
	} {
		if got, err := profilerAddr(v); err == nil {
			t.Errorf("profilerAddr(%q) = %q, want an error", v, got)
		}
	}
}
