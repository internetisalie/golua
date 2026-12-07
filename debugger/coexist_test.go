package debugger_test

import (
	"sync"
	"testing"

	"github.com/internetisalie/golua/debugger"
	rt "github.com/internetisalie/golua/runtime"
)

// errRecorder is a second Debugger, such as a host's trace recorder.
type errRecorder struct {
	mu     sync.Mutex
	events []rt.DebugEvent
}

func (r *errRecorder) OnEvent(t *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
	return nil
}

func (r *errRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.events)
}

// The hub attaching, changing its mask and detaching leaves another Debugger
// of the runtime alone.
func TestHubCoexistsWithOtherDebugger(t *testing.T) {
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{})
	id := hub.Attach("vm", r)
	rec := &errRecorder{}
	hrec := r.AddDebugger(rec, rt.HookFlagError|rt.HookFlagAbort)
	defer hrec.Remove()

	run := func(name string) {
		t.Helper()
		if err := <-runAsync(r, name, "local x = 1\nerror('boom')\n"); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}

	run("@a.lua")
	if n := rec.count(); n != 1 {
		t.Fatalf("recorder got %d events with the hub attached, want 1", n)
	}

	// A session with a breakpoint turns the hub's line events on, and
	// ending it turns them off: the recorder's mask is not touched.
	hub.BeginSession(false)
	if err := hub.SetBreakpoint("nowhere.lua", 1); err != nil {
		t.Fatal(err)
	}
	run("@b.lua")
	hub.Done()
	run("@c.lua")
	if n := rec.count(); n != 3 {
		t.Fatalf("recorder got %d events, want 3", n)
	}

	hub.Detach(id)
	run("@d.lua")
	if n := rec.count(); n != 4 {
		t.Fatalf("recorder got %d events after the hub detached, want 4", n)
	}
	if hrec.Mask() != rt.HookFlagError|rt.HookFlagAbort {
		t.Fatalf("recorder mask = %v, changed by the hub", hrec.Mask())
	}
}
