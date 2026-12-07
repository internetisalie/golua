package debugger_test

import (
	"testing"
	"time"

	"github.com/internetisalie/golua/debugger"
	rt "github.com/internetisalie/golua/runtime"
)

func expectEvent(t *testing.T, hub *debugger.Hub) debugger.PauseInfo {
	t.Helper()
	select {
	case info := <-hub.Events():
		return info
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pause event")
	}
	return debugger.PauseInfo{}
}

func expectNoEvent(t *testing.T, hub *debugger.Hub) {
	t.Helper()
	select {
	case info := <-hub.Events():
		t.Fatalf("unexpected second pause notification: %+v", info)
	case <-time.After(100 * time.Millisecond):
	}
}

// Under PauseSingle, a second VM stopping while the controller still looks at
// the first stop stays paused silently and is announced (and made active)
// only when the controller resumes.
func TestMultiVMPauseSingleOneNotificationPerStop(t *testing.T) {
	rA := newTestRuntime(t)
	rB := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{PauseMode: debugger.PauseSingle})
	idA := hub.Attach("A", rA)
	idB := hub.Attach("B", rB)
	hub.BeginSession(false)
	defer hub.Done()

	if err := hub.SetBreakpoint("a.lua", 2); err != nil {
		t.Fatal(err)
	}
	if err := hub.SetBreakpoint("b.lua", 2); err != nil {
		t.Fatal(err)
	}
	doneA := runAsync(rA, "@a.lua", "local x = 1\nx = x + 1\n")
	first := expectEvent(t, hub)

	if first.TargetID != idA || first.Reason != debugger.StopBreakpoint {
		t.Fatalf("first notification = %+v, want A breakpoint", first)
	}
	other := idB
	doneOther := runAsync(rB, "@b.lua", "local x = 1\nx = x + 1\n")
	ctx, cancel := waitCtx(t)
	defer cancel()
	if _, err := hub.WaitPaused(ctx, other); err != nil {
		t.Fatalf("other VM did not pause: %v", err)
	}
	expectNoEvent(t, hub)
	if got := hub.ActiveTarget(); got != idA {
		t.Fatalf("active target = %v, want A (the announced stop)", got)
	}

	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	second := expectEvent(t, hub)
	if second.TargetID != other || second.Reason != debugger.StopBreakpoint || second.Line != 2 {
		t.Fatalf("second notification = %+v, want breakpoint on target %v line 2", second, other)
	}
	if got := hub.ActiveTarget(); got != other {
		t.Fatalf("active target = %v, want %v after promotion", got, other)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []<-chan error{doneA, doneOther} {
		if err := <-ch; err != nil {
			t.Fatal(err)
		}
	}
}

// Under PauseAll, two VMs that both decide to stop in the same window (B's
// watch is being evaluated when A hits its breakpoint) produce one
// notification; Continue keeps B's stop paused and announces it.
func TestMultiVMPauseAllSameWindowOneNotification(t *testing.T) {
	rA := newTestRuntime(t)
	rB := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{PauseMode: debugger.PauseAll})
	idA := hub.Attach("A", rA)
	idB := hub.Attach("B", rB)
	hub.BeginSession(false)
	defer hub.Done()

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	gate := rt.NewGoFunction(func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return c.PushingNext1(t.Runtime, rt.BoolValue(true)), nil
	}, "gate", 0, false)
	rB.GlobalEnv().Set(rt.StringValue("gate"), rt.FunctionValue(gate))

	// In A, gate is nil so the watch errors and counts as false.
	if _, err := hub.AddWatch("gate and gate()"); err != nil {
		t.Fatal(err)
	}
	if err := hub.SetBreakpoint("a.lua", 2); err != nil {
		t.Fatal(err)
	}

	doneB := runAsync(rB, "@b.lua", "local y = 1\ny = y + 1\n")
	<-entered // B is inside its watch evaluation, not yet frozen.
	doneA := runAsync(rA, "@a.lua", "local x = 1\nx = x + 1\n")
	first := expectEvent(t, hub)
	if first.TargetID != idA || first.Reason != debugger.StopBreakpoint {
		t.Fatalf("first notification = %+v, want A breakpoint", first)
	}
	if err := hub.RemoveWatch(0); err != nil {
		t.Fatal(err)
	}
	close(release)
	ctx, cancel := waitCtx(t)
	defer cancel()
	if _, err := hub.WaitPaused(ctx, idB); err != nil {
		t.Fatalf("B did not pause: %v", err)
	}
	expectNoEvent(t, hub)

	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	second := expectEvent(t, hub)
	if second.TargetID != idB || second.Reason != debugger.StopWatch {
		t.Fatalf("second notification = %+v, want B watch stop", second)
	}
	if got := hub.ActiveTarget(); got != idB {
		t.Fatalf("active target = %v, want B", got)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []<-chan error{doneA, doneB} {
		if err := <-ch; err != nil {
			t.Fatal(err)
		}
	}
}

// StepOver/StepOut requested while the target runs take the line the running
// code reaches next as their origin and then stop, instead of never stopping.
func TestStepOverAndOutWhileRunningStop(t *testing.T) {
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	hub.BeginSession(false)
	defer hub.Done()

	src := `local function inc(n)
  return n + 1
end
local function loop()
  local c = 0
  while true do
    c = inc(c)
    if c > 1e7 then c = 0 end
  end
end
loop()
`
	done := runAsync(r, "@run.lua", src)
	time.Sleep(10 * time.Millisecond)
	if err := hub.StepOver(0); err != nil {
		t.Fatal(err)
	}
	if info := expectEvent(t, hub); info.Reason != debugger.StopStep || info.File != "run.lua" {
		t.Fatalf("StepOver while running: %+v, want step stop in run.lua", info)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := hub.StepOut(0); err != nil {
		t.Fatal(err)
	}
	// Captured inside inc (line 2): stops back in loop; captured in loop:
	// loop never returns, so suspend instead if no stop arrives.
	select {
	case info := <-hub.Events():
		if info.Reason != debugger.StopStep {
			t.Fatalf("StepOut while running: %+v", info)
		}
	case <-time.After(500 * time.Millisecond):
		hub.Suspend(0)
		expectEvent(t, hub)
	}
	hub.Exit()
	if err := <-done; err == nil {
		t.Fatal("expected ErrDebugExit")
	}
}
