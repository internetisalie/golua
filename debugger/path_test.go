package debugger_test

import (
	"testing"
	"time"

	"github.com/internetisalie/golua/debugger"
)

// A chunk named relative to the parent of BASEDIR ("../lib/x.lua") resolves
// against BASEDIR like MobDebug does, so a breakpoint on its absolute path
// (what controllers send for files outside BASEDIR) matches.
func TestRelativeParentSourceMatchesBreakpoint(t *testing.T) {
	if d, k := debugger.NormalizePath("@../lib/x.lua", "/home/u/proj/", false); d != "/home/u/lib/x.lua" || k != d {
		t.Fatalf("NormalizePath(../lib/x.lua) = %q, %q; want /home/u/lib/x.lua", d, k)
	}
	if d, _ := debugger.NormalizePath(`@..\..\x.lua`, "/home/u/proj/", false); d != "/home/x.lua" {
		t.Fatalf("NormalizePath(..\\..\\x.lua) = %q, want /home/x.lua", d)
	}

	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{BaseDir: "/home/u/proj"})
	hub.Attach("main", r)
	hub.BeginSession(false)
	defer hub.Done()
	if err := hub.SetBreakpoint("/home/u/lib/x.lua", 2); err != nil {
		t.Fatal(err)
	}
	done := runAsync(r, "@../lib/x.lua", "local a = 1\na = a + 1\n")
	var info debugger.PauseInfo
	select {
	case info = <-hub.Events():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for breakpoint")
	}
	if info.Reason != debugger.StopBreakpoint || info.File != "/home/u/lib/x.lua" || info.Line != 2 {
		t.Fatalf("pause = %+v, want breakpoint at /home/u/lib/x.lua:2", info)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
