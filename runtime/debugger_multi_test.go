package runtime_test

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
)

// traceRecorder is what a host attaches to record where a call ended badly:
// the first error or abort event since it was reset, with a trace.
type traceRecorder struct {
	mu     sync.Mutex
	n      int // events received
	event  rt.DebugEvent
	cause  error
	frames []string // "source:line name", innermost first
}

func (r *traceRecorder) OnEvent(t *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n++
	if r.n > 1 {
		return nil // keep the innermost (first) one
	}
	r.event = event
	r.cause = t.CurrentError()
	for i := 0; c != nil && i < 32; c, i = c.Next(), i+1 {
		if info := c.DebugInfo(); info != nil {
			r.frames = append(r.frames, fmt.Sprintf("%s:%d %s", info.Source, info.CurrentLine, info.Name))
		}
	}
	return nil
}

func (r *traceRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.n, r.event, r.cause, r.frames = 0, 0, nil, nil
}

func (r *traceRecorder) get() (int, rt.DebugEvent, error, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n, r.event, r.cause, append([]string(nil), r.frames...)
}

func loadChunk(t *testing.T, r *rt.Runtime, name, src string) rt.Value {
	t.Helper()
	clos, err := r.CompileAndLoadLuaChunk(name, []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	return rt.FunctionValue(clos)
}

func TestDebuggersGetOnlyTheirEvents(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	lines := &testDebugger{}
	calls := &testDebugger{}
	errs := &testDebugger{}
	r.AddDebugger(lines, rt.HookFlagLine)
	hc := r.AddDebugger(calls, rt.HookFlagCall|rt.HookFlagReturn)
	r.AddDebugger(errs, rt.HookFlagError|rt.HookFlagAbort)

	src := "local function f(x)\n  return x + 1\nend\nlocal y = f(1)\nerror('boom ' .. y)\n"
	if _, err := runChunk(t, r, "@multi.lua", src); err == nil {
		t.Fatal("expected an error")
	}
	check := func(name string, d *testDebugger, allowed ...rt.DebugEvent) {
		t.Helper()
		evts := d.snapshot()
		if len(evts) == 0 {
			t.Fatalf("%s: no events", name)
		}
	next:
		for _, e := range evts {
			for _, a := range allowed {
				if e.event == a {
					continue next
				}
			}
			t.Fatalf("%s: unexpected event %v", name, e.event)
		}
	}
	check("lines", lines, rt.DebugEventLine)
	check("calls", calls, rt.DebugEventCall, rt.DebugEventTailCall, rt.DebugEventReturn)
	check("errors", errs, rt.DebugEventError)
	// The error happens in the Go function error.
	if e := errs.snapshot(); len(e) != 1 || e[0].name != "error" || !strings.Contains(e[0].errMsg, "multi.lua:5: boom 2") {
		t.Fatalf("error events = %+v, want one in error with 'boom 2'", e)
	}

	// Changing one mask leaves the others alone.
	hc.SetMask(0)
	if hc.Mask() != 0 {
		t.Fatalf("Mask() = %v after SetMask(0)", hc.Mask())
	}
	nCalls, nLines := len(calls.snapshot()), len(lines.snapshot())
	if _, err := runChunk(t, r, "@multi.lua", src); err == nil {
		t.Fatal("expected an error")
	}
	if len(calls.snapshot()) != nCalls {
		t.Fatal("debugger with mask 0 still gets events")
	}
	if len(lines.snapshot()) <= nLines || len(errs.snapshot()) != 2 {
		t.Fatal("other debuggers stopped getting events")
	}
	hc.Remove()
	hc.Remove() // twice is fine
	hc.SetMask(rt.HookFlagCall)
	if hc.Mask() != 0 {
		t.Fatal("SetMask after Remove re-enabled the debugger")
	}
}

// The order of attachment is the order of delivery, and an error from a
// Debugger stops the event there.
func TestDebuggersOrder(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	var order []string
	stop := errors.New("stop here")
	first := &testDebugger{onEvt: func(*rt.Thread, rt.Cont, rt.DebugEvent, int32) error {
		order = append(order, "first")
		return nil
	}}
	second := &testDebugger{onEvt: func(*rt.Thread, rt.Cont, rt.DebugEvent, int32) error {
		order = append(order, "second")
		return stop
	}}
	third := &testDebugger{}
	r.AddDebugger(first, rt.HookFlagLine)
	r.AddDebugger(second, rt.HookFlagLine)
	r.AddDebugger(third, rt.HookFlagLine)
	_, err := runChunk(t, r, "@order.lua", "local x = 1\n")
	if err == nil || !strings.Contains(err.Error(), "stop here") {
		t.Fatalf("err = %v, want stop here", err)
	}
	if strings.Join(order, ",") != "first,second" || len(third.snapshot()) != 0 {
		t.Fatalf("order = %v, third got %d", order, len(third.snapshot()))
	}
}

// Debuggers are added, reconfigured and removed from other goroutines while
// the VM runs.  Meant for -race.
func TestDebuggersAddRemoveWhileRunning(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	var running atomic.Bool
	running.Store(true)
	var wg sync.WaitGroup
	for g := 0; g < 3; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; running.Load(); i++ {
				d := &testDebugger{}
				h := r.AddDebugger(d, rt.HookFlagCall<<(i%3)|rt.HookFlagError)
				h.SetMask(rt.HookFlagLine | rt.HookFlagAbort)
				_ = h.Mask()
				h.Remove()
			}
		}(g)
	}
	kept := &testDebugger{}
	hk := r.AddDebugger(kept, rt.HookFlagError)
	src := `local function f(n) local s = 0 for i = 1, n do s = s + i end return s end
local t = 0
for i = 1, 2000 do t = t + f(10) end
pcall(error, "caught")
error("end")
`
	for i := 0; i < 20; i++ {
		if _, err := runChunk(t, r, "@race.lua", src); err == nil {
			t.Fatal("expected an error")
		}
	}
	running.Store(false)
	wg.Wait()
	if n := len(kept.snapshot()); n != 20 {
		t.Fatalf("kept debugger got %d error events, want 20", n)
	}
	hk.Remove()
}

const spinSrc = `local function spin()
  local x = 0
  while true do
    x = x + 1
  end
end
local function outer()
  spin()
end
outer()
`

func TestDebuggerAbortOnQuotaKill(t *testing.T) {
	if !rt.QuotasAvailable {
		t.Skip("needs quotas")
	}
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()
	rec := &traceRecorder{}
	r.AddDebugger(rec, rt.HookFlagError|rt.HookFlagAbort)

	f := loadChunk(t, r, "@spin.lua", spinSrc)
	th := r.MainThread()
	_, err := th.CallContext(rt.RuntimeContextDef{HardLimits: rt.RuntimeResources{Cpu: 100000}}, func() error {
		_, err := rt.Call1(th, f)
		return err
	})
	var term rt.ContextTerminationError
	if !errors.As(err, &term) {
		t.Fatalf("err = %v, want a ContextTerminationError", err)
	}
	n, ev, cause, frames := rec.get()
	if n != 1 || ev != rt.DebugEventAbort {
		t.Fatalf("got %d events, first %v, want 1 abort", n, ev)
	}
	if !errors.As(cause, &term) {
		t.Fatalf("cause = %v, want the ContextTerminationError", cause)
	}
	if len(frames) < 3 || !strings.HasPrefix(frames[0], "@spin.lua:") || !strings.HasSuffix(frames[0], " spin") ||
		frames[1] != "@spin.lua:8 outer" {
		t.Fatalf("trace = %q, want spin (in the loop) then outer:8", frames)
	}
	if frames[0] != "@spin.lua:3 spin" && frames[0] != "@spin.lua:4 spin" {
		t.Fatalf("innermost frame = %q, want the loop of spin", frames[0])
	}

	// The same, in a coroutine (a light thread, then one in a goroutine).
	// A Go function without NoYieldAcross puts a coroutine in a goroutine.
	fg := r.SetEnvGoFunc(r.GlobalEnv(), "force_goroutine", func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		if !t.HasGoroutine() {
			return nil, errors.New("no goroutine")
		}
		return c.Next(), nil
	}, 0, false)
	fg.SolemnlyDeclareCompliance(rt.ComplyCpuSafe | rt.ComplyMemSafe | rt.ComplyTimeSafe | rt.ComplyIoSafe)
	for _, wrap := range []string{"coroutine.wrap(spin)()", "coroutine.wrap(function() force_goroutine() spin() end)()"} {
		rec.reset()
		src := strings.TrimSuffix(spinSrc, "outer()\n") + wrap + "\n"
		f = loadChunk(t, r, "@spin.lua", src)
		_, err = th.CallContext(rt.RuntimeContextDef{HardLimits: rt.RuntimeResources{Cpu: 100000}}, func() error {
			_, err := rt.Call1(th, f)
			return err
		})
		if !errors.As(err, &term) {
			t.Fatalf("err = %v, want a ContextTerminationError", err)
		}
		n, ev, _, frames = rec.get()
		t.Logf("%s: %d events, trace %q", wrap, n, frames)
		if n == 0 || ev != rt.DebugEventAbort || len(frames) == 0 || !strings.HasSuffix(frames[0], " spin") {
			t.Fatalf("%s: got %d events, first %v, trace %q; want an abort in spin", wrap, n, ev, frames)
		}
	}
}

func TestDebuggerAbortOnGoPanic(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()
	rec := &traceRecorder{}
	r.AddDebugger(rec, rt.HookFlagError|rt.HookFlagAbort)
	r.SetEnvGoFunc(r.GlobalEnv(), "hostboom", func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		panic("host boom")
	}, 0, false)

	src := "local function f()\n  local y = 1\n  hostboom()\nend\nf()\n"
	f := loadChunk(t, r, "@panic.lua", src)
	var recovered interface{}
	func() {
		defer func() { recovered = recover() }()
		_, _ = rt.Call1(r.MainThread(), f)
	}()
	if recovered != "host boom" {
		t.Fatalf("recovered %v, want the panic value unchanged", recovered)
	}
	n, ev, cause, frames := rec.get()
	if n == 0 || ev != rt.DebugEventAbort || cause != rt.ErrRunAborted {
		t.Fatalf("got %d events, first %v cause %v; want an abort with ErrRunAborted", n, ev, cause)
	}
	// The innermost frame is the Go function or, if the VM called it
	// without a continuation of its own, f; f is at line 3 either way.
	i := 0
	if strings.HasSuffix(frames[0], " hostboom") {
		i = 1
	}
	if len(frames) <= i+1 || frames[i] != "@panic.lua:3 f" {
		t.Fatalf("trace = %q, want [hostboom] f:3 ...", frames)
	}

	// The thread is usable again, and normal returns and caught errors do
	// not fire any event.
	rec.reset()
	r.SetEnvGoFunc(r.GlobalEnv(), "hosterr", func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		return nil, errors.New("host error")
	}, 0, false)
	r.SetEnvGoFunc(r.GlobalEnv(), "in_goroutine", func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		return c.PushingNext1(t.Runtime, rt.BoolValue(t.HasGoroutine())), nil
	}, 0, false)
	v, err := runChunk(t, r, "@ok.lua", `
local ok1 = pcall(error, "x")
local ok2 = pcall(hosterr)
local ok3 = pcall(function() local t = nil; return t.x end)
local ok4 = xpcall(error, debug.traceback, "y")
local co = coroutine.wrap(function() coroutine.yield(1) end)
co()
local co2 = coroutine.create(function() coroutine.yield(1) end)
coroutine.resume(co2)
coroutine.close(co2)
local co3 = coroutine.create(function() coroutine.yield(in_goroutine()) end)
local _, g = coroutine.resume(co3)
coroutine.close(co3) -- unwinds the goroutine with a panic
return g and not (ok1 or ok2 or ok3 or ok4)
`)
	if err != nil || !v.AsBool() {
		t.Fatalf("got %v, %v", v, err)
	}
	if n, ev, _, frames := rec.get(); n != 0 {
		t.Fatalf("got %d events (first %v at %q), want none", n, ev, frames)
	}
}

// A plain uncaught error reports the frame where the error happened, also
// when it has been through a message handler.
func TestDebuggerUncaughtErrorTrace(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()
	rec := &traceRecorder{}
	r.AddDebugger(rec, rt.HookFlagError|rt.HookFlagAbort)

	src := "local function f()\n  local y = nil\n  return y.x\nend\nlocal function g()\n  f()\nend\ng()\n"
	f := loadChunk(t, r, "@err.lua", src)
	th := r.MainThread()
	handler := rt.FunctionValue(rt.NewGoFunction(func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		return c.PushingNext1(t.Runtime, c.Arg(0)), nil
	}, "handler", 1, false))
	for _, def := range []rt.RuntimeContextDef{{}, {MessageHandler: handler.AsCallable()}} {
		rec.reset()
		_, err := th.CallContext(def, func() error {
			_, err := rt.Call1(th, f)
			return err
		})
		if err == nil {
			t.Fatal("expected an error")
		}
		n, ev, cause, frames := rec.get()
		if n != 1 || ev != rt.DebugEventError || cause == nil {
			t.Fatalf("got %d events, first %v, cause %v; want 1 error", n, ev, cause)
		}
		if len(frames) < 2 || frames[0] != "@err.lua:3 f" || frames[1] != "@err.lua:6 g" {
			t.Fatalf("trace = %q, want f:3 g:6 ...", frames)
		}
	}
}
