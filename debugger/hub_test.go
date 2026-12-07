package debugger_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/internetisalie/golua/debugger"
	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
)

func newTestRuntime(t *testing.T) *rt.Runtime {
	t.Helper()
	r := rt.New(io.Discard, rt.WithDebugInfo())
	t.Cleanup(lib.LoadAll(r))
	return r
}

func runAsync(r *rt.Runtime, name, src string) <-chan error {
	ch := make(chan error, 1)
	go func() {
		clos, err := r.CompileAndLoadLuaChunk(name, []byte(src), rt.TableValue(r.GlobalEnv()))
		if err != nil {
			ch <- err
			return
		}
		_, err = rt.Call1(r.MainThread(), rt.FunctionValue(clos))
		ch <- err
	}()
	return ch
}

func waitCtx(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(context.Background(), 3*time.Second)
}

func TestPathNormalization(t *testing.T) {
	if got := debugger.NormalizeBaseDir(`C:\Users\dev\proj`); got != "C:/Users/dev/proj/" {
		t.Fatalf("NormalizeBaseDir = %q, want C:/Users/dev/proj/", got)
	}
	if got := debugger.NormalizeBaseDir("/a/b/"); got != "/a/b/" {
		t.Fatalf("NormalizeBaseDir = %q, want /a/b/", got)
	}

	cases := []struct {
		raw, base string
		ci        bool
		wantDisp  string
		wantKey   string
	}{
		{"@/proj/src/foo.lua", "/proj/", false, "src/foo.lua", "src/foo.lua"},
		{"@./src/../src/Foo.lua", "", false, "src/Foo.lua", "src/Foo.lua"},
		{`@C:\Proj\Src\Foo.lua`, "c:/proj/", true, "Src/Foo.lua", "src/foo.lua"},
		{"=stdin", "/proj/", false, "=stdin", "=stdin"},
		{"[Go]", "/proj/", false, "[Go]", "[Go]"},
	}
	for _, tc := range cases {
		disp, key := debugger.NormalizePath(tc.raw, tc.base, tc.ci)
		if disp != tc.wantDisp || key != tc.wantKey {
			t.Errorf("NormalizePath(%q, %q, %v) = (%q, %q), want (%q, %q)",
				tc.raw, tc.base, tc.ci, disp, key, tc.wantDisp, tc.wantKey)
		}
	}
}

func TestBreakpointsAndBaseDir(t *testing.T) {
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{BaseDir: "/proj/root"})
	hub.Attach("main", r)
	defer hub.Done()

	if err := hub.SetBreakpoint("sub/app.lua", 3); err != nil {
		t.Fatal(err)
	}

	src := `local a = 1
local b = 2
local c = a + b
local d = c + 1
return d
`
	done := runAsync(r, "@/proj/root/sub/app.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	info, err := hub.WaitPaused(ctx, 0)
	if err != nil {
		t.Fatalf("WaitPaused: %v", err)
	}
	if info.Reason != debugger.StopBreakpoint || info.File != "sub/app.lua" || info.Line != 3 {
		t.Fatalf("unexpected pause: %+v", info)
	}

	frames, err := hub.Stack(0)
	if err != nil {
		t.Fatalf("Stack: %v", err)
	}
	if len(frames) == 0 || frames[0].File != "sub/app.lua" || frames[0].CurrentLine != 3 {
		t.Fatalf("unexpected stack frame[0]: %+v", frames)
	}

	// Test "-" shorthand and DeleteBreakpoint.
	if err := hub.SetBreakpoint("-", 4); err != nil {
		t.Fatalf("SetBreakpoint '-': %v", err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	info2, err := hub.WaitPaused(ctx, 0)
	if err != nil {
		t.Fatalf("WaitPaused line 4: %v", err)
	}
	if info2.Line != 4 {
		t.Fatalf("line = %d, want 4", info2.Line)
	}

	if err := hub.DeleteBreakpoint("*", 0); err != nil {
		t.Fatal(err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("script failed: %v", err)
	}
}

func TestSteppingIntoOverOut(t *testing.T) {
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	defer hub.Done()

	if err := hub.SetBreakpoint("step.lua", 9); err != nil {
		t.Fatal(err)
	}
	src := `local function inner(x)
	local y = x + 1
	local z = y * 2
	return z
end
local function outer(x)
	return inner(x)
end
local a = inner(1)
local b = outer(2)
local ok = pcall(function() error("x") end)
local c = a + b + (ok and 1 or 0)
return c
`
	done := runAsync(r, "@step.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	// Hit line 9: local a = inner(1)
	info, err := hub.WaitPaused(ctx, 0)
	if err != nil || info.Line != 9 {
		t.Fatalf("bp hit = (%+v, %v), want line 9", info, err)
	}

	// StepInto enters inner at line 2.
	if err := hub.StepInto(0); err != nil {
		t.Fatal(err)
	}
	info, err = hub.WaitPaused(ctx, 0)
	if err != nil || info.Line != 2 {
		t.Fatalf("StepInto = (%+v, %v), want line 2", info, err)
	}

	// StepOut exits inner back to main at line 10 (local b = outer(2)).
	if err := hub.StepOut(0); err != nil {
		t.Fatal(err)
	}
	info, err = hub.WaitPaused(ctx, 0)
	if err != nil || info.Line != 10 {
		t.Fatalf("StepOut = (%+v, %v), want line 10", info, err)
	}

	// StepOver skips over outer(2) -> lands on line 11 (pcall).
	if err := hub.StepOver(0); err != nil {
		t.Fatal(err)
	}
	info, err = hub.WaitPaused(ctx, 0)
	if err != nil || info.Line != 11 {
		t.Fatalf("StepOver outer = (%+v, %v), want line 11", info, err)
	}

	// StepOver skips over pcall(error) -> lands on line 12 (depth tracking immune to pcall unwinding).
	if err := hub.StepOver(0); err != nil {
		t.Fatal(err)
	}
	info, err = hub.WaitPaused(ctx, 0)
	if err != nil || info.Line != 12 {
		t.Fatalf("StepOver pcall = (%+v, %v), want line 12", info, err)
	}

	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("script error: %v", err)
	}
}

func TestSteppingAcrossCoroutineResumeAndYield(t *testing.T) {
	for _, heavy := range []bool{false, true} {
		name := "light"
		if heavy {
			name = "goroutine"
		}
		t.Run(name, func(t *testing.T) {
			r := newTestRuntime(t)
			if heavy {
				// Go function without NoYieldAcross forces goroutine-backed coroutine.
				r.SetEnvGoFunc(r.GlobalEnv(), "maybe_heavy", func(th *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
					return c.Next(), nil
				}, 0, false)
			} else {
				r.SetEnvGoFunc(r.GlobalEnv(), "maybe_heavy", func(th *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
					return c.Next(), nil
				}, 0, false, rt.NoYieldAcross)
			}

			hub := debugger.NewHub(debugger.Config{})
			hub.Attach("main", r)
			defer hub.Done()

			// Line 8: breakpoint on first resume (test OVER across resume).
			// Line 4: breakpoint inside coroutine right on yield (test OVER across yield).
			if err := hub.SetBreakpoint("coro.lua", 8); err != nil {
				t.Fatal(err)
			}
			src := `local co = coroutine.create(function()
	maybe_heavy()
	local x = 10
	coroutine.yield(x)
	local y = x + 5
	return y
end)
local ok1, v1 = coroutine.resume(co)
local after1 = v1 + 1
local ok2, v2 = coroutine.resume(co)
local after2 = v2 + 1
return after1 + after2
`
			done := runAsync(r, "@coro.lua", src)
			ctx, cancel := waitCtx(t)
			defer cancel()

			// 1. Hit line 8, OVER across first coroutine.resume -> must NOT stop inside co, lands on line 9.
			info, err := hub.WaitPaused(ctx, 0)
			if err != nil || info.Line != 8 {
				t.Fatalf("hit line 8: (%+v, %v)", info, err)
			}
			if err := hub.StepOver(0); err != nil {
				t.Fatal(err)
			}
			info, err = hub.WaitPaused(ctx, 0)
			if err != nil || info.Line != 9 {
				t.Fatalf("OVER across coroutine.resume = (%+v, %v), want line 9", info, err)
			}

			// 2. Now test OVER inside coroutine hitting yield: set breakpoint on line 4 of a fresh coroutine run.
			if err := hub.Continue(0); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("first run error: %v", err)
			}

			// Second run: break on line 4 (coroutine.yield) and OVER -> must pause in resumer at line 9!
			hub.ClearBreakpoints()
			if err := hub.SetBreakpoint("coro.lua", 4); err != nil {
				t.Fatal(err)
			}
			done2 := runAsync(r, "@coro.lua", src)
			info, err = hub.WaitPaused(ctx, 0)
			if err != nil || info.Line != 4 {
				t.Fatalf("hit coroutine line 4: (%+v, %v)", info, err)
			}
			if err := hub.StepOver(0); err != nil {
				t.Fatal(err)
			}
			info, err = hub.WaitPaused(ctx, 0)
			if err != nil || info.Line != 9 {
				t.Fatalf("OVER across coroutine.yield = (%+v, %v), want resumer line 9", info, err)
			}

			// Third test: break on line 5 (after second resume) and OUT -> coroutine finishes (ThreadDead), pauses in resumer at line 11!
			hub.ClearBreakpoints()
			if err := hub.SetBreakpoint("coro.lua", 5); err != nil {
				t.Fatal(err)
			}
			if err := hub.Continue(0); err != nil {
				t.Fatal(err)
			}
			info, err = hub.WaitPaused(ctx, 0)
			if err != nil || info.Line != 5 {
				t.Fatalf("hit coroutine line 5: (%+v, %v)", info, err)
			}
			if err := hub.StepOut(0); err != nil {
				t.Fatal(err)
			}
			info, err = hub.WaitPaused(ctx, 0)
			if err != nil || info.Line != 11 {
				t.Fatalf("OUT when coroutine finishes = (%+v, %v), want resumer line 11", info, err)
			}

			if err := hub.Continue(0); err != nil {
				t.Fatal(err)
			}
			if err := <-done2; err != nil {
				t.Fatalf("second run error: %v", err)
			}
		})
	}
}

func TestSuspendAndExitInTightLoop(t *testing.T) {
	r := newTestRuntime(t)
	var started atomic.Bool
	r.SetEnvGoFunc(r.GlobalEnv(), "signal_started", func(th *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		started.Store(true)
		return c.Next(), nil
	}, 0, false, rt.NoYieldAcross)

	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)

	done := runAsync(r, "@loop.lua", "signal_started()\nwhile true do end\n")
	deadline := time.Now().Add(2 * time.Second)
	for !started.Load() {
		if time.Now().After(deadline) {
			t.Fatal("loop did not start")
		}
		time.Sleep(time.Millisecond)
	}

	hub.Suspend(0)
	ctx, cancel := waitCtx(t)
	defer cancel()
	info, err := hub.WaitPaused(ctx, 0)
	if err != nil {
		t.Fatalf("WaitPaused after Suspend: %v", err)
	}
	if info.Reason != debugger.StopSuspend || info.Line != 2 {
		t.Fatalf("unexpected suspend info: %+v", info)
	}

	hub.Exit()
	err = <-done
	if !errors.Is(err, debugger.ErrDebugExit) {
		t.Fatalf("expected ErrDebugExit, got %v", err)
	}
}

func TestInitialPauseAndMidRunAttach(t *testing.T) {
	t.Run("wait_on_start", func(t *testing.T) {
		r := newTestRuntime(t)
		hub := debugger.NewHub(debugger.Config{BaseDir: "/app"})
		hub.Attach("main", r)
		hub.BeginSession(true)

		done := runAsync(r, "@/app/entry.lua", "local x = 1\nlocal y = x + 2\nreturn y\n")
		ctx, cancel := waitCtx(t)
		defer cancel()

		info, err := hub.WaitPaused(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if info.Reason != debugger.StopEntry || info.File != "entry.lua" || info.Line != 1 {
			t.Fatalf("unexpected entry pause: %+v", info)
		}

		// STACK before Continue must return the real paused frame (Lunar DEBUG-05 Probe E).
		frames, err := hub.Stack(0)
		if err != nil || len(frames) == 0 || frames[0].File != "entry.lua" || frames[0].CurrentLine != 1 {
			t.Fatalf("STACK before Continue = (%+v, %v)", frames, err)
		}

		hub.Done()
		if err := <-done; err != nil {
			t.Fatalf("script failed: %v", err)
		}
	})

	t.Run("mid_run_attach", func(t *testing.T) {
		r := newTestRuntime(t)
		var running atomic.Bool
		r.SetEnvGoFunc(r.GlobalEnv(), "mark", func(th *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
			running.Store(true)
			return c.Next(), nil
		}, 0, false, rt.NoYieldAcross)

		hub := debugger.NewHub(debugger.Config{BaseDir: "/app"})
		hub.Attach("main", r)

		// Script runs with no debugger active until controller connects mid-run.
		done := runAsync(r, "@/app/spin.lua", "keep = true\nmark()\nwhile keep do end\nreturn 1\n")
		deadline := time.Now().Add(2 * time.Second)
		for !running.Load() {
			if time.Now().After(deadline) {
				t.Fatal("spin loop did not start")
			}
			time.Sleep(time.Millisecond)
		}

		// Mid-run attach arms StepInto -> pauses on line 3 with StopEntry!
		hub.BeginSession(true)
		ctx, cancel := waitCtx(t)
		defer cancel()

		info, err := hub.WaitPaused(ctx, 0)
		if err != nil {
			t.Fatalf("WaitPaused on mid-run attach: %v", err)
		}
		if info.Reason != debugger.StopEntry || info.File != "spin.lua" || info.Line != 3 {
			t.Fatalf("unexpected mid-run pause: %+v", info)
		}

		// STACK before RUN returns real paused frame.
		frames, err := hub.Stack(0)
		if err != nil || len(frames) == 0 || frames[0].File != "spin.lua" || frames[0].CurrentLine != 3 {
			t.Fatalf("STACK before RUN = (%+v, %v)", frames, err)
		}

		// Mutate global via EXEC so the loop finishes after Done().
		if _, err := hub.Eval(0, "keep = false", 1); err != nil {
			t.Fatalf("Eval keep = false: %v", err)
		}
		hub.Done()
		if err := <-done; err != nil {
			t.Fatalf("script failed: %v", err)
		}
	})
}

func TestStackUpvaluesAndEval(t *testing.T) {
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	defer hub.Done()

	if err := hub.SetBreakpoint("up.lua", 6); err != nil {
		t.Fatal(err)
	}
	src := `G = 100
local up = 10
local function make()
	local function f()
		up = up + 1
		return up + G
	end
	return f
end
local fn = make()
RESULT = fn()
`
	done := runAsync(r, "@up.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	if _, err := hub.WaitPaused(ctx, 0); err != nil {
		t.Fatal(err)
	}

	frames, err := hub.Stack(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) < 2 {
		t.Fatalf("expected >= 2 frames, got %d", len(frames))
	}
	// Verify upvalue `up` is visible in frame 0 (value 11 after line 5).
	var foundUp bool
	for _, u := range frames[0].Upvalues {
		if u.Name == "up" {
			foundUp = true
			if n, ok := u.Value.TryInt(); !ok || n != 11 {
				t.Fatalf("upvalue up = %v, want 11", u.Value)
			}
		}
	}
	if !foundUp {
		t.Fatalf("upvalue 'up' not found in frame 0: %+v", frames[0].Upvalues)
	}

	// Eval reads upvalue + global and returns multiple values.
	vals, err := hub.Eval(0, "return up, G, up + G", 1)
	if err != nil {
		t.Fatalf("Eval read: %v", err)
	}
	if len(vals) != 3 {
		t.Fatalf("got %d values, want 3", len(vals))
	}
	if n, _ := vals[2].TryInt(); n != 111 {
		t.Fatalf("up + G = %d, want 111", n)
	}

	// Eval mutates upvalue and global live.
	if _, err := hub.Eval(0, "up = 50; G = 200", 1); err != nil {
		t.Fatalf("Eval write: %v", err)
	}

	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("script failed: %v", err)
	}
	res := r.GlobalEnv().Get(rt.StringValue("RESULT"))
	if n, _ := res.TryInt(); n != 250 {
		t.Fatalf("RESULT = %d, want 250 (up=50 + G=200)", n)
	}
}

func TestEvalLimitsAndQuotaPause(t *testing.T) {
	if !rt.QuotasAvailable {
		t.Skip("quotas disabled (-tags noquotas)")
	}
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{
		EvalLimits: rt.RuntimeResources{Cpu: 2000},
	})
	hub.Attach("main", r)
	defer hub.Done()

	if err := hub.SetBreakpoint("quota.lua", 2); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := r.MainThread().CallContext(rt.RuntimeContextDef{
			HardLimits: rt.RuntimeResources{Millis: 60, Cpu: 50000, Memory: 1 << 20},
		}, func() error {
			clos, err := r.CompileAndLoadLuaChunk("@quota.lua", []byte("G = 41\nRESULT = G + 1\n"), rt.TableValue(r.GlobalEnv()))
			if err != nil {
				return err
			}
			_, err = rt.Call1(r.MainThread(), rt.FunctionValue(clos))
			return err
		})
		done <- err
	}()

	ctx, cancel := waitCtx(t)
	defer cancel()
	if _, err := hub.WaitPaused(ctx, 0); err != nil {
		t.Fatal(err)
	}

	// Sleep longer than parent's 60ms hard wall-clock limit while paused.
	time.Sleep(120 * time.Millisecond)

	// Runaway EXEC hits EvalLimits cleanly without killing parent.
	_, err := hub.Eval(0, "while true do end", 1)
	var termErr rt.ContextTerminationError
	if !errors.As(err, &termErr) {
		t.Fatalf("expected ContextTerminationError for runaway EXEC, got %v", err)
	}

	// Subsequent normal EXEC still succeeds (verifies compliant proxy _ENV works under Cpu eval limit!).
	vals, err := hub.Eval(0, "return G + 1", 1)
	if err != nil {
		t.Fatalf("normal EXEC under EvalLimits failed: %v", err)
	}
	if len(vals) != 1 || vals[0].AsInt() != 42 {
		t.Fatalf("normal EXEC = %v, want [42]", vals)
	}

	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("parent VM failed after pause/runaway eval: %v", err)
	}
	if n, _ := r.GlobalEnv().Get(rt.StringValue("RESULT")).TryInt(); n != 42 {
		t.Fatalf("RESULT = %d, want 42", n)
	}
}

func TestWatchesBoundedAndErrorSafe(t *testing.T) {
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{
		EvalLimits: rt.RuntimeResources{Cpu: 500},
	})
	hub.Attach("main", r)
	defer hub.Done()

	// Syntax error rejected immediately.
	if _, err := hub.AddWatch("1 +"); err == nil {
		t.Fatal("expected syntax error for invalid watch")
	}

	// Watch 1: erroring expression (nil index) -> treated as falsy.
	w1, err := hub.AddWatch("no_such_table.field == 1")
	if err != nil {
		t.Fatal(err)
	}
	// Watch 2: runaway expression when quotas enabled -> bounded by EvalLimits, treated as falsy.
	if rt.QuotasAvailable {
		if _, err := hub.AddWatch("(function() while true do end end)()"); err != nil {
			t.Fatal(err)
		}
	}
	// Watch 3: real condition.
	wMatch, err := hub.AddWatch("counter == 3")
	if err != nil {
		t.Fatal(err)
	}

	src := `counter = 0
for i = 1, 5 do
	counter = i
	local dummy = counter * 2
end
return counter
`
	done := runAsync(r, "@watch.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	info, err := hub.WaitPaused(ctx, 0)
	if err != nil {
		t.Fatalf("WaitPaused for watch: %v", err)
	}
	if info.Reason != debugger.StopWatch || info.WatchIndex != wMatch || info.Line != 4 {
		t.Fatalf("unexpected watch pause: %+v (want watch %d at line 4)", info, wMatch)
	}

	// Remove matching watch; invalid watch ID returns ErrInvalidWatch.
	if err := hub.RemoveWatch(999); !errors.Is(err, debugger.ErrInvalidWatch) {
		t.Fatalf("RemoveWatch(999) = %v, want ErrInvalidWatch", err)
	}
	if err := hub.RemoveWatch(wMatch); err != nil {
		t.Fatal(err)
	}
	if err := hub.RemoveWatch(w1); err != nil {
		t.Fatal(err)
	}

	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("script failed: %v", err)
	}
}

func TestUnhandledErrorEvent(t *testing.T) {
	r := newTestRuntime(t)
	hub := debugger.NewHub(debugger.Config{})
	id := hub.Attach("main", r)
	hub.BeginSession(false)
	defer hub.Done()

	// Errors caught by pcall, by a pcall across a Go boundary (table.sort's
	// comparator), and by coroutine.resume must not be reported: they do not
	// end the program.
	src := `pcall(function() error('caught') end)
pcall(function() table.sort({3, 2, 1}, function() error('sortcmp') end) end)
coroutine.resume(coroutine.create(function() error('incoro') end))
error('kaboom')
`
	done := runAsync(r, "@err.lua", src)
	runErr := <-done
	if runErr == nil {
		t.Fatal("expected error from script")
	}
	select {
	case info := <-hub.Events():
		t.Fatalf("unexpected event before ReportUncaughtError: %+v", info)
	default:
	}

	hub.ReportUncaughtError(id, runErr)
	select {
	case info := <-hub.Events():
		if info.Reason != debugger.StopError {
			t.Fatalf("reason = %v, want StopError", info.Reason)
		}
		if info.TargetID != id {
			t.Fatalf("target = %v, want %v", info.TargetID, id)
		}
		if info.Error == nil || !strings.Contains(info.Error.Error(), "kaboom") {
			t.Fatalf("unexpected error: %v", info.Error)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for StopError event")
	}

	// ErrDebugExit is a clean stop, not an error.
	hub.ReportUncaughtError(id, debugger.ErrDebugExit)
	select {
	case info := <-hub.Events():
		t.Fatalf("unexpected event for ErrDebugExit: %+v", info)
	default:
	}
}

func TestMultiVMPauseAllAndThreadSwitching(t *testing.T) {
	rA := newTestRuntime(t)
	rB := newTestRuntime(t)

	var bStarted atomic.Bool
	rB.SetEnvGoFunc(rB.GlobalEnv(), "b_started", func(th *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		bStarted.Store(true)
		return c.Next(), nil
	}, 0, false, rt.NoYieldAcross)

	var pauseCount, resumeCount, attachCount, detachCount atomic.Int32
	hub := debugger.NewHub(debugger.Config{
		PauseMode: debugger.PauseAll,
		OnAttach:  func() { attachCount.Add(1) },
		OnDetach:  func() { detachCount.Add(1) },
		OnPause:   func(debugger.PauseInfo) { pauseCount.Add(1) },
		OnResume:  func() { resumeCount.Add(1) },
	})

	idA := hub.Attach("botA", rA, debugger.WithSourcePrefix("botA"))
	idB := hub.Attach("botB", rB, debugger.WithSourcePrefix("botB"))
	hub.BeginSession(false)

	if err := hub.SetBreakpoint("botA/main.lua", 3); err != nil {
		t.Fatal(err)
	}

	// Start botB spinning first so it is definitely running when botA hits its breakpoint.
	doneB := runAsync(rB, "@main.lua", "botName = 'B'\nkeepB = true\nb_started()\nwhile keepB do end\nreturn botName\n")
	deadline := time.Now().Add(2 * time.Second)
	for !bStarted.Load() {
		if time.Now().After(deadline) {
			t.Fatal("botB did not start")
		}
		time.Sleep(time.Millisecond)
	}

	// Start botA; it will hit botA/main.lua:3 and freeze botB via PauseAll.
	doneA := runAsync(rA, "@main.lua", "botName = 'A'\nlocal x = 1\nlocal y = x + 1\nlocal z = y + 1\nreturn z\n")

	ctx, cancel := waitCtx(t)
	defer cancel()

	// Both botA and botB should pause!
	infoA, err := hub.WaitPaused(ctx, idA)
	if err != nil {
		t.Fatalf("WaitPaused botA: %v", err)
	}
	if infoA.TargetID != idA || infoA.File != "botA/main.lua" || infoA.Line != 3 {
		t.Fatalf("unexpected botA pause: %+v", infoA)
	}
	infoB, err := hub.WaitPaused(ctx, idB)
	if err != nil {
		t.Fatalf("WaitPaused botB (PauseAll): %v", err)
	}
	if infoB.TargetID != idB || infoB.File != "botB/main.lua" {
		t.Fatalf("unexpected botB pause: %+v", infoB)
	}

	// Only ONE OnPause callback should have fired for the PauseAll stop.
	if got := pauseCount.Load(); got != 1 {
		t.Fatalf("OnPause count = %d, want 1", got)
	}

	// Targets() lists both bots as paused, with botA active.
	targets := hub.Targets()
	if len(targets) != 2 {
		t.Fatalf("len(Targets) = %d, want 2", len(targets))
	}
	if targets[0].Name != "botA" || targets[0].Status != debugger.StatusPaused || !targets[0].Active {
		t.Fatalf("unexpected target[0]: %+v", targets[0])
	}
	if targets[1].Name != "botB" || targets[1].Status != debugger.StatusPaused || targets[1].Active {
		t.Fatalf("unexpected target[1]: %+v", targets[1])
	}

	// Switch active target to botB by name and inspect its Stack + Eval.
	if gotID, err := hub.SelectTargetByName("botB"); err != nil || gotID != idB {
		t.Fatalf("SelectTargetByName(botB) = (%d, %v), want %d", gotID, err, idB)
	}
	framesB, err := hub.Stack(0)
	if err != nil || len(framesB) == 0 || framesB[0].File != "botB/main.lua" {
		t.Fatalf("botB stack = (%+v, %v)", framesB, err)
	}
	valsB, err := hub.Eval(0, "keepB = false; return botName", 1)
	if err != nil || len(valsB) != 1 || valsB[0].AsString() != "B" {
		t.Fatalf("botB eval = (%v, %v), want [B]", valsB, err)
	}

	// Switch back to botA and StepOver -> botA advances to line 4 while botB stays paused.
	if err := hub.SelectTarget(idA); err != nil {
		t.Fatal(err)
	}
	if err := hub.StepOver(0); err != nil {
		t.Fatal(err)
	}
	infoA2, err := hub.WaitPaused(ctx, idA)
	if err != nil || infoA2.Line != 4 {
		t.Fatalf("botA StepOver = (%+v, %v), want line 4", infoA2, err)
	}

	// Continue resumes BOTH botA and botB.
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-doneA; err != nil {
		t.Fatalf("botA failed: %v", err)
	}
	if err := <-doneB; err != nil {
		t.Fatalf("botB failed: %v", err)
	}

	hub.Done()
	if pauseCount.Load() != resumeCount.Load() {
		t.Fatalf("unbalanced OnPause (%d) vs OnResume (%d)", pauseCount.Load(), resumeCount.Load())
	}
	if attachCount.Load() != 1 || detachCount.Load() != 1 {
		t.Fatalf("attach/detach = (%d, %d), want (1, 1)", attachCount.Load(), detachCount.Load())
	}
}

func TestHubLocalsStackEvalAndWatches(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	t.Cleanup(lib.LoadAll(r))

	hub := debugger.NewHub(debugger.Config{})
	if !hub.HasLocals() {
		t.Fatalf("expected HasLocals() == true")
	}
	hub.Attach("main", r)
	hub.BeginSession(true)

	src := `local function inner(p, ...)
	local x = 10
	local cap = 1
	local function getCap() return cap end
	do
		local x = 20
		local tag = "in-block"
		_G.res1 = p + x + cap
	end
	_G.res2 = x + cap + getCap()
	return ...
end

local function outer()
	local callerLocal = 50
	local a, b = inner(5, "va1", "va2")
	_G.callerFinal = callerLocal
	_G.vaOut = a .. ":" .. b
end

local function watchLoop()
	local total = 0
	for i = 1, 5 do
		total = total + i
	end
	_G.loopTotal = total
end

outer()
watchLoop()
`
	done := runAsync(r, "@locals_hub.lua", src)
	ctx, cancel := waitCtx(t)
	defer cancel()

	// Entry pause
	if _, err := hub.WaitPaused(ctx, 0); err != nil {
		t.Fatalf("entry pause: %v", err)
	}
	// Breakpoint on line 8 (`_G.res1 = p + x + cap`) inside inner's `do` block
	if err := hub.SetBreakpoint("locals_hub.lua", 8); err != nil {
		t.Fatal(err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	ev, err := hub.WaitPaused(ctx, 0)
	if err != nil || ev.Line != 8 {
		t.Fatalf("bp line 8: (%+v, %v)", ev, err)
	}

	// Inspect STACK frames[0] (inner) and frames[1] (outer)
	frames, err := hub.Stack(0)
	if err != nil || len(frames) < 2 {
		t.Fatalf("Stack: len=%d err=%v", len(frames), err)
	}
	findVar := func(vars []debugger.VarEntry, name string) (debugger.VarEntry, bool) {
		var found debugger.VarEntry
		ok := false
		for _, v := range vars {
			if v.Name == name {
				found = v
				ok = true
			}
		}
		return found, ok
	}
	if v, ok := findVar(frames[0].Locals, "p"); !ok || v.Value.AsInt() != 5 {
		t.Fatalf("frame[0] local p = (%+v, %v), want 5", v, ok)
	}
	if v, ok := findVar(frames[0].Locals, "x"); !ok || v.Value.AsInt() != 20 {
		t.Fatalf("frame[0] shadowed local x = (%+v, %v), want 20 (all: %+v)", v, ok, frames[0].Locals)
	}
	if v, ok := findVar(frames[0].Locals, "tag"); !ok || v.Value.AsString() != "in-block" {
		t.Fatalf("frame[0] dead-but-in-scope local tag = (%+v, %v), want in-block", v, ok)
	}
	if v, ok := findVar(frames[0].Locals, "(vararg 1)"); !ok || v.Value.AsString() != "va1" {
		t.Fatalf("frame[0] (vararg 1) = (%+v, %v), want va1", v, ok)
	}
	if v, ok := findVar(frames[0].Locals, "(vararg 2)"); !ok || v.Value.AsString() != "va2" {
		t.Fatalf("frame[0] (vararg 2) = (%+v, %v), want va2", v, ok)
	}
	if v, ok := findVar(frames[1].Locals, "callerLocal"); !ok || v.Value.AsInt() != 50 {
		t.Fatalf("frame[1] callerLocal = (%+v, %v), want 50 (all: %+v)", v, ok, frames[1].Locals)
	}

	// EXEC: read shadowed local x (inner=20), mutate inner x -> 200, boxed cap -> 7,
	// read varargs via `return ...`, and mutate caller frame (frame=2) local `callerLocal` -> 500!
	vals, err := hub.Eval(0, "return x, cap, ...", 1)
	if err != nil || len(vals) != 4 || vals[0].AsInt() != 20 || vals[1].AsInt() != 1 || vals[2].AsString() != "va1" || vals[3].AsString() != "va2" {
		t.Fatalf("Eval frame 1 return x, cap, ... = (%v, %v)", vals, err)
	}
	if _, err := hub.Eval(0, "x = 200; cap = 7", 1); err != nil {
		t.Fatalf("Eval mutate frame 1: %v", err)
	}
	if vals2, err := hub.Eval(0, "callerLocal = callerLocal + 450; return callerLocal", 2); err != nil || len(vals2) != 1 || vals2[0].AsInt() != 500 {
		t.Fatalf("Eval frame 2 callerLocal = (%v, %v)", vals2, err)
	}

	// Add a watch on local loop variable `i == 4`, remove breakpoint, and continue.
	if err := hub.DeleteBreakpoint("locals_hub.lua", 8); err != nil {
		t.Fatal(err)
	}
	wid, err := hub.AddWatch("i == 4")
	if err != nil {
		t.Fatalf("AddWatch: %v", err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	wev, err := hub.WaitPaused(ctx, 0)
	if err != nil || wev.Reason != debugger.StopWatch || wev.WatchIndex != wid {
		t.Fatalf("expected watch %d pause on i == 4, got (%+v, %v)", wid, wev, err)
	}
	if wvals, err := hub.Eval(0, "return i, total", 1); err != nil || len(wvals) != 2 || wvals[0].AsInt() != 4 || wvals[1].AsInt() != 6 {
		t.Fatalf("Eval at watch pause = (%v, %v), want (4, 6)", wvals, err)
	}

	// Remove watch and let program finish.
	if err := hub.RemoveWatch(wid); err != nil {
		t.Fatal(err)
	}
	if err := hub.Continue(0); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("script failed: %v", err)
	}

	// Check mutated results propagated to Lua execution!
	// res1 = p(5) + inner x(200) + cap(7) = 212
	// res2 = outer x(10) + cap(7) + getCap()(7) = 24
	// callerFinal = 500, vaOut = "va1:va2", loopTotal = 15
	env := r.GlobalEnv()
	if got := env.Get(rt.StringValue("res1")).AsInt(); got != 212 {
		t.Fatalf("res1 = %d, want 212", got)
	}
	if got := env.Get(rt.StringValue("res2")).AsInt(); got != 24 {
		t.Fatalf("res2 = %d, want 24", got)
	}
	if got := env.Get(rt.StringValue("callerFinal")).AsInt(); got != 500 {
		t.Fatalf("callerFinal = %d, want 500", got)
	}
	if got := env.Get(rt.StringValue("vaOut")).AsString(); got != "va1:va2" {
		t.Fatalf("vaOut = %q, want va1:va2", got)
	}
	if got := env.Get(rt.StringValue("loopTotal")).AsInt(); got != 15 {
		t.Fatalf("loopTotal = %d, want 15", got)
	}
}

