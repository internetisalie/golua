package debugger_test

import (
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/internetisalie/golua/debugger"
	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
)

// Finding #1 & #2: EXEC with coroutine.yield(), coroutine.close(), and light
// coroutine resume never panics, never deadlocks, and never leaks debugger events;
// SETW containing a light coroutine evaluates cleanly without recursion.
func TestHardeningExecAndWatchCoroutines(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	t.Cleanup(lib.LoadAll(r))

	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	hub.BeginSession(true)
	defer hub.Done()

	src := `local n = 0
for i = 1, 5 do
	n = n + i
end
return n
`
	done := runAsync(r, "@exec_co.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	if _, err := hub.WaitPaused(ctx, 0); err != nil {
		t.Fatalf("initial pause: %v", err)
	}

	// 1. EXEC running top-level coroutine.yield() must return a Lua error, not panic.
	if _, err := hub.Eval(0, "coroutine.yield(1)", 1); err == nil {
		t.Fatal("expected error from EXEC coroutine.yield(1)")
	}

	// 2. EXEC creating, resuming, yielding, and closing a light coroutine must succeed.
	vals, err := hub.Eval(0, `
		local co = coroutine.create(function(x)
			coroutine.yield(x + 10)
			return x + 20
		end)
		local ok1, v1 = coroutine.resume(co, 5)
		local okc = coroutine.close(co)
		return ok1 and okc and v1
	`, 1)
	if err != nil {
		t.Fatalf("EXEC light coroutine failed: %v", err)
	}
	if len(vals) != 1 || vals[0] != rt.IntValue(15) {
		t.Fatalf("EXEC light coroutine = %v, want [15]", vals)
	}

	// 3. Watch expression that runs a light coroutine must not recurse or deadlock.
	wid, err := hub.AddWatch(`(function()
		local co = coroutine.create(function() return n == 6 end)
		local ok, res = coroutine.resume(co)
		return ok and res
	end)()`)
	if err != nil {
		t.Fatalf("AddWatch: %v", err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatalf("Continue: %v", err)
	}
	ev, err := hub.WaitPaused(ctx, 0)
	if err != nil {
		t.Fatalf("WaitPaused watch: %v", err)
	}
	if ev.Reason != debugger.StopWatch || ev.WatchIndex != wid {
		t.Fatalf("expected watch %d pause, got %+v", wid, ev)
	}

	if err := hub.RemoveWatch(wid); err != nil {
		t.Fatal(err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("script failed: %v", err)
	}
}

// Finding #3: Hub.Exit unwinds past pcall, xpcall, and coroutine.resume, and
// a subsequent BeginSession clears exitRequested so the VM can be debugged again.
func TestHardeningExitUncatchableAndReconnect(t *testing.T) {
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	hub.BeginSession(true)

	src := `
		caught_xpcall = false
		local co = coroutine.create(function()
			return xpcall(function()
				return pcall(function()
					local x = 1
					return x + 1
				end)
			end, function(e)
				caught_xpcall = true
				return e
			end)
		end)
		return coroutine.resume(co)
	`
	done := runAsync(r, "@exit_test.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	if _, err := hub.WaitPaused(ctx, 0); err != nil {
		t.Fatalf("initial pause: %v", err)
	}
	if err := hub.SetBreakpoint("exit_test.lua", 6); err != nil {
		t.Fatal(err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if ev, err := hub.WaitPaused(ctx, 0); err != nil || ev.Line != 6 {
		t.Fatalf("bp pause = (%+v, %v), want line 6", ev, err)
	}

	// EXIT must unwind out of pcall + xpcall + coroutine.resume with ErrDebugExit.
	hub.Exit()
	err := <-done
	if !errors.Is(err, debugger.ErrDebugExit) {
		t.Fatalf("VM returned %v, want ErrDebugExit", err)
	}
	if rt.Truth(r.GlobalEnv().Get(rt.StringValue("caught_xpcall"))) {
		t.Fatal("xpcall handler should not run on ErrDebugExit")
	}

	// Reconnecting a fresh session must clear exitRequested and run cleanly.
	hub.BeginSession(true)
	defer hub.Done()
	done2 := runAsync(r, "@reconnect.lua", `reconnect_ok = 42`)
	if _, err := hub.WaitPaused(ctx, 0); err != nil {
		t.Fatalf("second session pause: %v", err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("second run failed after Exit + BeginSession: %v", err)
	}
	if got := r.GlobalEnv().Get(rt.StringValue("reconnect_ok")); got != rt.IntValue(42) {
		t.Fatalf("reconnect_ok = %v, want 42", got)
	}
}

// Finding #4: STACK and EXEC inspect and mutate locals across metamethod
// Termination boundaries.
func TestHardeningStackAndExecAcrossMetamethod(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	t.Cleanup(lib.LoadAll(r))

	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	hub.BeginSession(true)
	defer hub.Done()

	src := `local mt = {
	__add = function(a, b)
		local mm_val = 10
		return mm_val + b
	end
}
local obj = setmetatable({}, mt)
local function caller()
	local caller_secret = 77
	local out = obj + 5
	return caller_secret, out
end
final_secret, final_out = caller()
`
	done := runAsync(r, "@mm_stack.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	if _, err := hub.WaitPaused(ctx, 0); err != nil {
		t.Fatalf("initial pause: %v", err)
	}
	if err := hub.SetBreakpoint("mm_stack.lua", 4); err != nil {
		t.Fatal(err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if ev, err := hub.WaitPaused(ctx, 0); err != nil || ev.Line != 4 {
		t.Fatalf("pause in __add = (%+v, %v), want line 4", ev, err)
	}

	frames, err := hub.Stack(0)
	if err != nil {
		t.Fatalf("Stack: %v", err)
	}
	if len(frames) < 2 {
		t.Fatalf("expected at least 2 Lua frames (__add and caller), got %d", len(frames))
	}
	// Frame 2 is caller() across __add Termination.
	foundCallerSecret := false
	for _, lv := range frames[1].Locals {
		if lv.Name == "caller_secret" && lv.Value == rt.IntValue(77) {
			foundCallerSecret = true
		}
	}
	if !foundCallerSecret {
		t.Fatalf("caller_secret not found in frames[1].Locals: %+v", frames[1].Locals)
	}

	// Mutate caller_secret in frame 2 via Eval.
	if _, err := hub.Eval(0, "caller_secret = 888", 2); err != nil {
		t.Fatalf("Eval frame 2 across metamethod: %v", err)
	}

	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("script failed: %v", err)
	}
	if got := r.GlobalEnv().Get(rt.StringValue("final_secret")); got != rt.IntValue(888) {
		t.Fatalf("final_secret = %v, want 888", got)
	}
}

// Finding #9: Detaching the sole paused target clears inPausedState and fires OnResume.
func TestHardeningDetachPausedTargetFiresOnResume(t *testing.T) {
	var pauses, resumes atomic.Int32
	hub := debugger.NewHub(debugger.Config{
		OnPause:  func(debugger.PauseInfo) { pauses.Add(1) },
		OnResume: func() { resumes.Add(1) },
	})
	r := newTestRuntime(t)
	id := hub.Attach("main", r)
	hub.BeginSession(true)

	done := runAsync(r, "@detach.lua", `local a = 1; local b = a + 2; return b`)
	ctx, cancel := waitCtx(t)
	defer cancel()

	if _, err := hub.WaitPaused(ctx, id); err != nil {
		t.Fatalf("WaitPaused: %v", err)
	}
	if pauses.Load() != 1 || resumes.Load() != 0 {
		t.Fatalf("before Detach: pauses=%d resumes=%d, want 1/0", pauses.Load(), resumes.Load())
	}

	hub.Detach(id)
	if err := <-done; err != nil {
		t.Fatalf("script failed after Detach: %v", err)
	}
	if resumes.Load() != 1 {
		t.Fatalf("after Detach of sole paused target: resumes=%d, want 1", resumes.Load())
	}

	// Attaching a new VM and pausing must fire OnPause again (inPausedState was reset).
	r2 := newTestRuntime(t)
	id2 := hub.Attach("second", r2)
	done2 := runAsync(r2, "@detach2.lua", `local x = 1; return x`)
	if _, err := hub.WaitPaused(ctx, id2); err != nil {
		t.Fatalf("second WaitPaused: %v", err)
	}
	if pauses.Load() != 2 {
		t.Fatalf("pauses after second attach/pause = %d, want 2", pauses.Load())
	}
	hub.Done()
	if err := <-done2; err != nil {
		t.Fatalf("second script failed: %v", err)
	}
	if pauses.Load() != resumes.Load() {
		t.Fatalf("unbalanced OnPause (%d) vs OnResume (%d)", pauses.Load(), resumes.Load())
	}
}

// Finding #14: Breakpoints registered BEFORE SetBaseDir are re-normalized when
// SetBaseDir is called and still hit.
func TestHardeningBreakpointSetBeforeSetBaseDir(t *testing.T) {
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	hub.BeginSession(true)
	defer hub.Done()

	// Register breakpoint with absolute path BEFORE SetBaseDir.
	if err := hub.SetBreakpoint("/workspace/proj/src/mod.lua", 3); err != nil {
		t.Fatal(err)
	}
	hub.SetBaseDir("/workspace/proj")

	src := `local a = 1
local b = 2
local c = a + b
return c
`
	done := runAsync(r, "@/workspace/proj/src/mod.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	// Entry pause on line 1
	if _, err := hub.WaitPaused(ctx, 0); err != nil {
		t.Fatalf("entry pause: %v", err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	ev, err := hub.WaitPaused(ctx, 0)
	if err != nil {
		t.Fatalf("breakpoint pause after SetBaseDir: %v", err)
	}
	if ev.Reason != debugger.StopBreakpoint || ev.File != "src/mod.lua" || ev.Line != 3 {
		t.Fatalf("unexpected pause = %+v, want StopBreakpoint src/mod.lua:3", ev)
	}

	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("script failed: %v", err)
	}
}

// Finding #15: Under PauseAll, stepping one VM does NOT fire OnResume while
// another VM remains paused; OnResume fires once when all VMs resume on Continue.
func TestHardeningPauseAllStepOverKeepsOnResumeSilent(t *testing.T) {
	var pauses, resumes atomic.Int32
	hub := debugger.NewHub(debugger.Config{
		PauseMode: debugger.PauseAll,
		OnPause:   func(debugger.PauseInfo) { pauses.Add(1) },
		OnResume:  func() { resumes.Add(1) },
	})

	rA := newTestRuntime(t)
	rB := newTestRuntime(t)
	idA := hub.Attach("vmA", rA)
	idB := hub.Attach("vmB", rB)
	hub.BeginSession(false)
	defer hub.Done()

	if err := hub.SetBreakpoint("a.lua", 2); err != nil {
		t.Fatal(err)
	}

	doneA := runAsync(rA, "@a.lua", `local x = 1
local y = x + 1
local z = y + 1
return z
`)
	rB.GlobalEnv().Set(rt.StringValue("keep"), rt.BoolValue(true))
	doneB := runAsync(rB, "@b.lua", `local k = 0
while keep do
	k = k + 1
end
return k
`)

	ctx, cancel := waitCtx(t)
	defer cancel()

	// Both VMs pause under PauseAll.
	if _, err := hub.WaitPaused(ctx, idA); err != nil {
		t.Fatalf("WaitPaused A: %v", err)
	}
	if _, err := hub.WaitPaused(ctx, idB); err != nil {
		t.Fatalf("WaitPaused B: %v", err)
	}
	if pauses.Load() != 1 || resumes.Load() != 0 {
		t.Fatalf("after PauseAll: pauses=%d resumes=%d, want 1/0", pauses.Load(), resumes.Load())
	}

	// StepOver on vmA while vmB remains paused: OnResume must NOT fire!
	if err := hub.SelectTarget(idA); err != nil {
		t.Fatal(err)
	}
	if err := hub.StepOver(idA); err != nil {
		t.Fatal(err)
	}
	if ev, err := hub.WaitPaused(ctx, idA); err != nil || ev.Line != 3 {
		t.Fatalf("StepOver A = (%+v, %v), want line 3", ev, err)
	}
	if resumes.Load() != 0 {
		t.Fatalf("OnResume fired %d times during StepOver while vmB stayed paused, want 0", resumes.Load())
	}
	if pauses.Load() != 1 {
		t.Fatalf("OnPause fired %d times while hub never left paused state, want 1", pauses.Load())
	}

	// Stop vmB's loop and Continue both VMs -> OnResume fires once.
	if _, err := hub.Eval(idB, "keep = false", 1); err != nil {
		t.Fatalf("Eval B: %v", err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-doneA; err != nil {
		t.Fatalf("vmA failed: %v", err)
	}
	if err := <-doneB; err != nil {
		t.Fatalf("vmB failed: %v", err)
	}
	if pauses.Load() != 1 || resumes.Load() != 1 {
		t.Fatalf("final pauses=%d resumes=%d, want 1/1", pauses.Load(), resumes.Load())
	}
}

// Finding #17: EXEC respects a local `_ENV` table and preserves an explicit
// `local _ENV = nil` instead of falling back to global `_G`.
func TestHardeningExecLocalEnvAndNilEnv(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	t.Cleanup(lib.LoadAll(r))
	r.GlobalEnv().Set(rt.StringValue("secret"), rt.StringValue("from_global"))

	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	hub.BeginSession(true)
	defer hub.Done()

	src := `local function customEnv()
	local _ENV = { secret = "from_custom_env" }
	local x = 1
	return x
end
local function nilEnv()
	local _ENV = nil
	local y = 2
	return y
end
customEnv()
nilEnv()
`
	done := runAsync(r, "@env_test.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	if _, err := hub.WaitPaused(ctx, 0); err != nil {
		t.Fatalf("entry pause: %v", err)
	}
	if err := hub.SetBreakpoint("env_test.lua", 4); err != nil {
		t.Fatal(err)
	}
	if err := hub.SetBreakpoint("env_test.lua", 9); err != nil {
		t.Fatal(err)
	}

	// Hit customEnv() line 4
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if ev, err := hub.WaitPaused(ctx, 0); err != nil || ev.Line != 4 {
		t.Fatalf("customEnv pause = (%+v, %v), want line 4", ev, err)
	}
	vals, err := hub.Eval(0, "return secret", 1)
	if err != nil {
		t.Fatalf("Eval in customEnv: %v", err)
	}
	if len(vals) != 1 || vals[0] != rt.StringValue("from_custom_env") {
		t.Fatalf("Eval secret in customEnv = %v, want [from_custom_env]", vals)
	}

	// Hit nilEnv() line 9: accessing a global must error (nil _ENV), NOT leak _G.secret!
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if ev, err := hub.WaitPaused(ctx, 0); err != nil || ev.Line != 9 {
		t.Fatalf("nilEnv pause = (%+v, %v), want line 9", ev, err)
	}
	if vals2, err := hub.Eval(0, "return secret", 1); err == nil {
		t.Fatalf("Eval global 'secret' under local _ENV = nil unexpectedly succeeded with %v", vals2)
	}
	// Reading a local variable still works under local _ENV = nil.
	vals3, err := hub.Eval(0, "return y", 1)
	if err != nil || len(vals3) != 1 || vals3[0] != rt.IntValue(2) {
		t.Fatalf("Eval local 'y' under local _ENV = nil = (%v, %v), want [2]", vals3, err)
	}

	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("script failed: %v", err)
	}
}

// WaitPaused reports a stop only after OnPause has returned, so an embedder
// that, say, stops its own clocks in OnPause sees them stopped first.
func TestWaitPausedAfterOnPause(t *testing.T) {
	var called atomic.Bool
	hub := debugger.NewHub(debugger.Config{
		OnPause: func(debugger.PauseInfo) {
			time.Sleep(50 * time.Millisecond)
			called.Store(true)
		},
	})
	r := newTestRuntime(t)
	id := hub.Attach("vm", r)
	hub.BeginSession(false)
	defer hub.Done()
	if err := hub.SetBreakpoint("w.lua", 2); err != nil {
		t.Fatal(err)
	}
	done := runAsync(r, "@w.lua", "local x = 1\nlocal y = x + 1\nreturn y\n")
	ctx, cancel := waitCtx(t)
	defer cancel()
	if _, err := hub.WaitPaused(ctx, id); err != nil {
		t.Fatalf("WaitPaused: %v", err)
	}
	if !called.Load() {
		t.Fatal("WaitPaused returned before OnPause finished")
	}
	if err := hub.Continue(id); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
}
