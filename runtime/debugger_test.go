package runtime_test

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
	"github.com/internetisalie/golua/safeio"
)

type recordedEvent struct {
	thread *rt.Thread
	event  rt.DebugEvent
	line   int32
	source string
	name   string
	errMsg string
}

type testDebugger struct {
	mu     sync.Mutex
	events []recordedEvent
	onEvt  func(t *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error
}

func (d *testDebugger) OnEvent(t *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error {
	var src, name string
	if c != nil {
		if info := c.DebugInfo(); info != nil {
			src = info.Source
			name = info.Name
		}
	}
	var errMsg string
	if err := t.CurrentError(); err != nil {
		errMsg = err.Error()
	}
	d.mu.Lock()
	d.events = append(d.events, recordedEvent{
		thread: t,
		event:  event,
		line:   line,
		source: src,
		name:   name,
		errMsg: errMsg,
	})
	d.mu.Unlock()
	if d.onEvt != nil {
		return d.onEvt(t, c, event, line)
	}
	return nil
}

func (d *testDebugger) snapshot() []recordedEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]recordedEvent, len(d.events))
	copy(out, d.events)
	return out
}

func runChunk(t *testing.T, r *rt.Runtime, name, src string) (rt.Value, error) {
	t.Helper()
	clos, err := r.CompileAndLoadLuaChunk(name, []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	return rt.Call1(r.MainThread(), rt.FunctionValue(clos))
}

func TestDebuggerEvents(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	dbg := &testDebugger{}
	hd := r.AddDebugger(dbg, rt.HookFlagLine|rt.HookFlagCall|rt.HookFlagReturn|rt.HookFlagError)

	src := `local function leaf(x)
	return x + 1
end
local function tail(x)
	return leaf(x)
end
local ok = pcall(function() error("caught") end)
local y = tail(41)
return (not ok) and y or 0
`
	val, err := runChunk(t, r, "@events.lua", src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n, ok := val.TryInt(); !ok || n != 42 {
		t.Fatalf("got %v, want 42", val)
	}

	evts := dbg.snapshot()
	var sawLine, sawCall, sawTailCall, sawReturn, sawError bool
	for _, e := range evts {
		switch e.event {
		case rt.DebugEventLine:
			sawLine = true
		case rt.DebugEventCall:
			sawCall = true
		case rt.DebugEventTailCall:
			sawTailCall = true
		case rt.DebugEventReturn:
			sawReturn = true
		case rt.DebugEventError:
			sawError = true
		}
	}
	if !sawLine || !sawCall || !sawTailCall || !sawReturn {
		t.Fatalf("missing events: line=%v call=%v tailcall=%v return=%v", sawLine, sawCall, sawTailCall, sawReturn)
	}
	if sawError {
		t.Fatalf("caught pcall error should not fire DebugEventError")
	}

	// Now trigger an unhandled error and verify DebugEventError fires with CurrentError().
	dbg2 := &testDebugger{}
	hd.Remove()
	r.AddDebugger(dbg2, rt.HookFlagError)
	_, err = runChunk(t, r, "@boom.lua", "local a = 1\nerror('unhandled boom')\n")
	if err == nil {
		t.Fatal("expected unhandled error")
	}
	evts2 := dbg2.snapshot()
	if len(evts2) != 1 {
		t.Fatalf("got %d error events, want 1: %+v", len(evts2), evts2)
	}
	if evts2[0].event != rt.DebugEventError {
		t.Fatalf("event = %v, want DebugEventError", evts2[0].event)
	}
	if !strings.Contains(evts2[0].errMsg, "unhandled boom") {
		t.Fatalf("CurrentError = %q, want substring 'unhandled boom'", evts2[0].errMsg)
	}
	if r.MainThread().CurrentError() != nil {
		t.Fatalf("CurrentError leaked outside callback: %v", r.MainThread().CurrentError())
	}
}

func TestDebuggerCoroutines(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	// A Go function without NoYieldAcross forces a coroutine onto a goroutine.
	r.SetEnvGoFunc(r.GlobalEnv(), "force_goroutine", func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		return c.PushingNext1(t.Runtime, rt.BoolValue(t.HasGoroutine())), nil
	}, 0, false)

	dbg := &testDebugger{}
	r.AddDebugger(dbg, rt.HookFlagLine)

	src := `
local light = coroutine.create(function()
	local a = 10
	coroutine.yield(a)
	return a + 5
end)
local heavy = coroutine.create(function()
	local g = force_goroutine()
	coroutine.yield(g)
	return 99
end)
local _, v1 = coroutine.resume(light)
local _, v2 = coroutine.resume(light)
local _, g = coroutine.resume(heavy)
local _, v3 = coroutine.resume(heavy)
return v1 + v2 + v3 + (g and 1 or 0)
`
	val, err := runChunk(t, r, "@coro.lua", src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n, ok := val.TryInt(); !ok || n != 125 {
		t.Fatalf("got %v, want 125", val)
	}

	threads := map[*rt.Thread]int{}
	for _, e := range dbg.snapshot() {
		if e.event == rt.DebugEventLine {
			threads[e.thread]++
		}
	}
	if len(threads) != 3 {
		t.Fatalf("expected line events across 3 distinct threads (main + light + heavy), got %d", len(threads))
	}
}

func TestDebuggerIndependentFromLuaHooks(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	dbg := &testDebugger{}
	r.AddDebugger(dbg, rt.HookFlagLine)

	// Script installs and clears its own debug.sethook mid-function, AND sets a
	// hook from inside an __index metamethod to verify immediate activation.
	src := `
local luaLines = {}
local function record(_, line)
	luaLines[#luaLines + 1] = line
end

debug.sethook(record, "l")
local x = 1
local y = x + 2
debug.sethook()
local z = y + 3

local metaLines = {}
local t = setmetatable({}, {
	__index = function()
		debug.sethook(function(_, l) metaLines[#metaLines + 1] = l end, "l")
		return 7
	end
})
local v = t.foo
local w = v + 1
debug.sethook()
return #luaLines, #metaLines, z + w
`
	clos, err := r.CompileAndLoadLuaChunk("@hooks.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatal(err)
	}
	term := rt.NewTerminationWith(nil, 3, false)
	if err := rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, term); err != nil {
		t.Fatal(err)
	}
	luaCount, _ := term.Get(0).TryInt()
	metaCount, _ := term.Get(1).TryInt()
	total, _ := term.Get(2).TryInt()
	if luaCount < 2 {
		t.Fatalf("expected >= 2 lua hook lines after mid-function sethook, got %d", luaCount)
	}
	if metaCount < 1 {
		t.Fatalf("expected >= 1 lua hook lines after __index metamethod sethook, got %d", metaCount)
	}
	if total != 14 {
		t.Fatalf("total = %d, want 14", total)
	}

	// Debugger must still have seen lines AFTER debug.sethook() cleared the Lua hook.
	var maxLine int32
	for _, e := range dbg.snapshot() {
		if e.event == rt.DebugEventLine && e.source == "@hooks.lua" && e.line > maxLine {
			maxLine = e.line
		}
	}
	if maxLine < 20 {
		t.Fatalf("debugger stopped receiving lines after Lua debug.sethook(): maxLine=%d", maxLine)
	}
}

func TestDebuggerLastLineDeduplicationAndSingleLineLoop(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	dbg := &testDebugger{}
	r.AddDebugger(dbg, rt.HookFlagLine)

	src := `local function id(x) return x end
local a = id(1) + id(2)
local i = 0
while i < 3 do i = i + 1 end
return a + i
`
	val, err := runChunk(t, r, "@lines.lua", src)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := val.TryInt(); !ok || n != 6 {
		t.Fatalf("got %v, want 6", val)
	}

	var line2Count, line4Count int
	for _, e := range dbg.snapshot() {
		if e.event == rt.DebugEventLine && e.source == "@lines.lua" {
			if e.line == 2 {
				line2Count++
			}
			if e.line == 4 {
				line4Count++
			}
		}
	}
	if line2Count != 1 {
		t.Fatalf("line 2 (with two calls on same line) fired %d times, want 1", line2Count)
	}
	if line4Count < 3 {
		t.Fatalf("single-line while loop on line 4 fired %d times, want >= 3", line4Count)
	}
}

func TestDebuggerAsyncAttachBreaksTightLoop(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	var started atomic.Bool
	r.SetEnvGoFunc(r.GlobalEnv(), "mark_started", func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		started.Store(true)
		return c.Next(), nil
	}, 0, false, rt.NoYieldAcross)

	stopErr := errors.New("stopped by debugger")
	var hits atomic.Int32
	dbg := &testDebugger{
		onEvt: func(t *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error {
			if event == rt.DebugEventLine {
				if hits.Add(1) >= 2 {
					return stopErr
				}
			}
			return nil
		},
	}

	done := make(chan error, 1)
	go func() {
		_, err := runChunk(t, r, "@loop.lua", "mark_started()\nwhile true do end\n")
		done <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for !started.Load() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for loop to start")
		}
		time.Sleep(time.Millisecond)
	}

	// Attach debugger concurrently from another goroutine while the single-line loop spins.
	hd := r.AddDebugger(dbg, rt.HookFlagLine)

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), stopErr.Error()) {
			t.Fatalf("got err %v, want %v", err, stopErr)
		}
	case <-time.After(2 * time.Second):
		hd.Remove()
		t.Fatal("timed out waiting for async-attached debugger to break single-line loop")
	}
}

func TestDebuggerSetInDebuggerSuppressesEvents(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	dbg := &testDebugger{}
	r.AddDebugger(dbg, rt.HookFlagLine|rt.HookFlagCall|rt.HookFlagReturn)

	r.MainThread().SetInDebugger(true)
	if !r.MainThread().InDebugger() {
		t.Fatal("expected InDebugger() == true")
	}
	val, err := runChunk(t, r, "@eval.lua", "local x = 1\nreturn x + 2\n")
	r.MainThread().SetInDebugger(false)
	if err != nil {
		t.Fatal(err)
	}
	if n, ok := val.TryInt(); !ok || n != 3 {
		t.Fatalf("got %v, want 3", val)
	}
	if evts := dbg.snapshot(); len(evts) != 0 {
		t.Fatalf("expected 0 debugger events while InDebugger=true, got %d", len(evts))
	}
}

func TestSuspendAccounting(t *testing.T) {
	if !rt.QuotasAvailable {
		t.Skip("quotas disabled (-tags noquotas)")
	}
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	// Push an outer context and an inner context with tight wall-clock, CPU, and memory limits.
	r.PushContext(rt.RuntimeContextDef{
		HardLimits: rt.RuntimeResources{Millis: 120, Cpu: 500000, Memory: 1 << 20},
	})
	defer r.PopContext()
	r.PushContext(rt.RuntimeContextDef{
		HardLimits: rt.RuntimeResources{Millis: 60, Cpu: 200000, Memory: 1 << 19},
	})
	defer r.PopContext()

	// Run a small chunk inside the debugger callback while accounting is suspended.
	evalClos, err := r.CompileAndLoadLuaChunk("@eval.lua", []byte(`
		local t = {}
		for i = 1, 200 do t[i] = {i, i + 1} end
		return #t
	`), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatal(err)
	}

	var pausedOnce bool
	var usedBefore, usedAfter rt.RuntimeResources
	dbg := &testDebugger{
		onEvt: func(th *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error {
			if event == rt.DebugEventLine && !pausedOnce {
				pausedOnce = true
				resume := r.SuspendAccounting()
				usedBefore = r.RuntimeContext().UsedResources()
				// Sleep longer than both inner (60ms) and outer (120ms) Millis limits.
				time.Sleep(150 * time.Millisecond)
				// Execute Lua code that allocates and releases continuations & tables while suspended.
				evalThread := rt.NewThread(r)
				evalThread.SetInDebugger(true)
				v, evalErr := rt.Call1(evalThread, rt.FunctionValue(evalClos))
				if evalErr != nil {
					resume()
					return evalErr
				}
				if n, ok := v.TryInt(); !ok || n != 200 {
					resume()
					return errors.New("unexpected eval result")
				}
				usedAfter = r.RuntimeContext().UsedResources()
				resume()
			}
			return nil
		},
	}
	r.AddDebugger(dbg, rt.HookFlagLine)

	val, err := runChunk(t, r, "@main.lua", "local sum = 0\nfor i = 1, 50 do sum = sum + i end\nreturn sum\n")
	if err != nil {
		t.Fatalf("paused context tripped limit or errored: %v", err)
	}
	if n, ok := val.TryInt(); !ok || n != 1275 {
		t.Fatalf("got %v, want 1275", val)
	}
	if !pausedOnce {
		t.Fatal("debugger never paused")
	}
	if usedAfter.Cpu != usedBefore.Cpu || usedAfter.Memory != usedBefore.Memory {
		t.Fatalf("suspended evaluation charged parent resources: before=%+v after=%+v", usedBefore, usedAfter)
	}
}

func TestPushIsolatedEvalContext(t *testing.T) {
	if !rt.QuotasAvailable {
		t.Skip("quotas disabled (-tags noquotas)")
	}
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	// Register a Go function that is NOT marked ComplyCpuSafe.
	r.SetEnvGoFunc(r.GlobalEnv(), "unsafe_cpu_fn", func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		return c.PushingNext1(t.Runtime, rt.IntValue(1)), nil
	}, 0, false)

	// Parent context: restricted FSAccess (NoAccess), ComplyIoSafe, and a tiny remaining CPU budget.
	r.PushContext(rt.RuntimeContextDef{
		HardLimits:    rt.RuntimeResources{Cpu: 50000, Memory: 1 << 20},
		RequiredFlags: rt.ComplyIoSafe,
	})
	defer r.PopContext()

	// Pre-compile eval snippets.
	runawayClos, err := r.CompileAndLoadLuaChunk("@runaway.lua", []byte("while true do end"), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatal(err)
	}
	okClos, err := r.CompileAndLoadLuaChunk("@ok.lua", []byte("local s = 0; for i = 1, 20 do s = s + i end; return s"), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatal(err)
	}
	unsafeClos, err := r.CompileAndLoadLuaChunk("@unsafe.lua", []byte("return unsafe_cpu_fn()"), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatal(err)
	}

	// Simulate pausing the parent with almost all of its CPU budget spent.
	r.RequireCPU(49900)
	resume := r.SuspendAccounting()
	parentUsedBefore := r.RuntimeContext().UsedResources()

	// 1. Zero limits is a no-op (unlimited while suspended).
	evalThread := rt.NewThread(r)
	evalThread.SetInDebugger(true)
	var v rt.Value
	err = evalThread.CallIsolatedEvalContext(rt.RuntimeResources{}, func() error {
		var callErr error
		v, callErr = rt.Call1(evalThread, rt.FunctionValue(okClos))
		return callErr
	})
	if err != nil {
		t.Fatalf("zero-limit eval failed: %v", err)
	}
	if n, ok := v.TryInt(); !ok || n != 210 {
		t.Fatalf("zero-limit eval = %v, want 210", v)
	}

	// 2. Non-zero limits: runaway eval terminates cleanly with ContextTerminationError without affecting parent.
	//    Note: limit (1000) > parent's remaining budget (100), verifying no clamping!
	var evalFlags rt.ComplianceFlags
	var evalFS *safeio.FSAccess
	evalThread2 := rt.NewThread(r)
	evalThread2.SetInDebugger(true)
	err = evalThread2.CallIsolatedEvalContext(rt.RuntimeResources{Cpu: 1000}, func() error {
		evalFlags = r.RuntimeContext().RequiredFlags()
		evalFS = r.FSAccess()
		_, callErr := rt.Call1(evalThread2, rt.FunctionValue(runawayClos))
		return callErr
	})
	var termErr rt.ContextTerminationError
	if !errors.As(err, &termErr) {
		t.Fatalf("expected ContextTerminationError for runaway eval, got %v", err)
	}
	if evalFlags&rt.ComplyIoSafe == 0 {
		t.Fatalf("isolated eval lost parent ComplyIoSafe flag: %v", evalFlags)
	}
	if evalFlags&rt.ComplyCpuSafe == 0 {
		t.Fatalf("isolated eval with Cpu limit missing ComplyCpuSafe flag: %v", evalFlags)
	}
	if evalFS.IsUnrestricted() {
		t.Fatal("isolated eval lost parent FSAccess restriction")
	}

	// 3. Non-CPU-safe Go function is rejected when Cpu eval limit is active.
	evalThread3 := rt.NewThread(r)
	evalThread3.SetInDebugger(true)
	unsafeErr := evalThread3.CallIsolatedEvalContext(rt.RuntimeResources{Cpu: 10000}, func() error {
		_, callErr := rt.Call1(evalThread3, rt.FunctionValue(unsafeClos))
		return callErr
	})
	if unsafeErr == nil {
		t.Fatal("expected non-ComplyCpuSafe function to fail under Cpu eval limit")
	}

	// 4. Parent status and usage must be completely untouched.
	parentUsedAfter := r.RuntimeContext().UsedResources()
	if r.RuntimeContext().Status() != rt.StatusLive {
		t.Fatalf("parent status = %v, want StatusLive", r.RuntimeContext().Status())
	}
	if parentUsedAfter != parentUsedBefore {
		t.Fatalf("parent resources mutated by isolated eval: before=%+v after=%+v", parentUsedBefore, parentUsedAfter)
	}
	resume()
}

func TestMarshalFormat16And17(t *testing.T) {
	r := rt.New(io.Discard)
	src := `local function inner(a, b, ...)
	return a + b
end
return inner
`
	clos, err := r.CompileAndLoadLuaChunk("@meta.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatal(err)
	}

	// Round-trip format 17 (string.dump refactors shared unit constants first).
	var buf bytes.Buffer
	if _, err := rt.MarshalConst(&buf, rt.CodeValue(r.RefactorCodeConsts(clos.Code)), 0); err != nil {
		t.Fatalf("MarshalConst failed: %v", err)
	}
	val, _, err := rt.UnmarshalConst(bytes.NewReader(buf.Bytes()), 0)
	if err != nil {
		t.Fatalf("UnmarshalConst v17 failed: %v", err)
	}
	roundTrip := val.AsCode()
	if !roundTrip.IsMain || roundTrip.LineDefined != 0 || roundTrip.LastLineDefined != 0 || !roundTrip.IsVararg {
		t.Fatalf("main chunk metadata mismatch: %+v", roundTrip)
	}
	// Load and run the round-tripped v17 binary chunk to inspect the nested closure's metadata.
	rtClos, err := r.LoadFromSourceOrCode("@meta.lua", buf.Bytes(), "b", rt.TableValue(r.GlobalEnv()), false)
	if err != nil {
		t.Fatalf("LoadFromSourceOrCode v17 failed: %v", err)
	}
	innerVal, err := rt.Call1(r.MainThread(), rt.FunctionValue(rtClos))
	if err != nil {
		t.Fatalf("running v17 chunk failed: %v", err)
	}
	inner := innerVal.AsClosure().Code
	if inner.IsMain {
		t.Errorf("inner.IsMain = true, want false")
	}
	if inner.LineDefined != 1 || inner.LastLineDefined != 3 {
		t.Errorf("inner lines = (%d, %d), want (1, 3)", inner.LineDefined, inner.LastLineDefined)
	}
	if inner.ParamCount != 2 || !inner.IsVararg {
		t.Errorf("inner params = (%d, vararg=%v), want (2, true)", inner.ParamCount, inner.IsVararg)
	}

	// Backwards-compatible read of format 16: a leaf chunk with no nested functions
	// differs from format 17 only in the version byte (index 3) and the 11 trailing metadata bytes.
	leafClos, err := r.CompileAndLoadLuaChunk("@leaf.lua", []byte("return 20 + 22"), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatal(err)
	}
	var leafBuf bytes.Buffer
	if _, err := rt.MarshalConst(&leafBuf, rt.CodeValue(r.RefactorCodeConsts(leafClos.Code)), 0); err != nil {
		t.Fatal(err)
	}
	raw17 := leafBuf.Bytes()
	if raw17[3] != 17 {
		t.Fatalf("expected format 17, got %d", raw17[3])
	}
	raw16 := append([]byte(nil), raw17[:len(raw17)-11]...)
	raw16[3] = 16

	val16, _, err := rt.UnmarshalConst(bytes.NewReader(raw16), 0)
	if err != nil {
		t.Fatalf("UnmarshalConst v16 failed: %v", err)
	}
	c16 := val16.AsCode()
	// Format 16 has no metadata, but the function a chunk holds is taken to
	// be a main chunk.
	if c16.LineDefined != 0 || c16.LastLineDefined != 0 || !c16.IsMain || c16.ParamCount != 0 || c16.IsVararg {
		t.Fatalf("expected zero metadata and IsMain for v16 chunk, got %+v", c16)
	}
	loaded16, err := r.LoadFromSourceOrCode("@leaf.lua", raw16, "b", rt.TableValue(r.GlobalEnv()), false)
	if err != nil {
		t.Fatalf("LoadFromSourceOrCode v16 failed: %v", err)
	}
	res, err := rt.Call1(r.MainThread(), rt.FunctionValue(loaded16))
	if err != nil {
		t.Fatalf("running v16 chunk failed: %v", err)
	}
	if n, ok := res.TryInt(); !ok || n != 42 {
		t.Fatalf("v16 chunk result = %v, want 42", res)
	}

	// Reject unsupported versions (15 and 18).
	for _, badVer := range []byte{15, 18} {
		bad := append([]byte(nil), raw17...)
		bad[3] = badVer
		if _, _, err := rt.UnmarshalConst(bytes.NewReader(bad), 0); err == nil {
			t.Errorf("expected error for format version %d", badVer)
		}
	}
}

// BenchmarkRecursiveFib exercises call/return heavy code with no debugger attached.
func BenchmarkRecursiveFib(b *testing.B) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()
	clos, err := r.CompileAndLoadLuaChunk("@fib.lua", []byte(`
		local function fib(n)
			if n < 2 then return n end
			return fib(n - 1) + fib(n - 2)
		end
		return fib
	`), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		b.Fatal(err)
	}
	fibFn, err := rt.Call1(r.MainThread(), rt.FunctionValue(clos))
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		v, err := rt.Call1(r.MainThread(), fibFn, rt.IntValue(20))
		if err != nil {
			b.Fatal(err)
		}
		if n, _ := v.TryInt(); n != 6765 {
			b.Fatalf("fib(20) = %d, want 6765", n)
		}
	}
}
