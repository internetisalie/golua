package main

import "testing"

func TestDebugCaseInsensitiveMatchesMobDebug(t *testing.T) {
	for goos, want := range map[string]bool{"windows": true, "darwin": true, "linux": false, "freebsd": false} {
		if got := debugCaseInsensitive(goos); got != want {
			t.Errorf("debugCaseInsensitive(%q) = %v, want %v", goos, got, want)
		}
	}
}
