package runtime_test

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
)

type testUncatchableErr struct{ msg string }

func (e testUncatchableErr) Error() string     { return e.msg }
func (e testUncatchableErr) Uncatchable() bool { return true }

// Finding #1: NewEvalThread forbids top-level coroutine.yield without panicking
// and supports creating/resuming/yielding/closing child coroutines.
func TestHardeningNewEvalThread(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	// Top-level yield on eval thread must return a Lua error, not panic.
	evalThread := rt.NewEvalThread(r)
	clos, err := r.CompileAndLoadLuaChunk("eval_yield", []byte(`return coroutine.yield(123)`), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	_, err = rt.Call1(evalThread, rt.FunctionValue(clos))
	if err == nil {
		t.Fatal("expected error from top-level coroutine.yield on NewEvalThread, got nil")
	}

	// Child coroutine create/resume/yield/close must work cleanly on eval thread.
	evalThread2 := rt.NewEvalThread(r)
	clos2, err := r.CompileAndLoadLuaChunk("eval_child_co", []byte(`
		local co = coroutine.create(function(x)
			coroutine.yield(x + 1)
			return x + 2
		end)
		local ok1, v1 = coroutine.resume(co, 10)
		local okc, cerr = coroutine.close(co)
		return ok1 and v1 == 11 and okc and cerr == nil
	`), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile child co: %v", err)
	}
	res, err := rt.Call1(evalThread2, rt.FunctionValue(clos2))
	if err != nil {
		t.Fatalf("child coroutine on eval thread failed: %v", err)
	}
	if !rt.Truth(res) {
		t.Fatalf("child coroutine on eval thread returned %v, want true", res)
	}
}

// Finding #2: Runtime.EnterDebugger suppresses Debugger.OnEvent across the entire
// runtime, including light coroutines resumed during debugger eval.
func TestHardeningEnterDebuggerSuppressesLightCoroutines(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	var evalEvents int
	var inEval bool
	dbg := &testDebugger{
		onEvt: func(th *rt.Thread, c rt.Cont, ev rt.DebugEvent, line int32) error {
			if inEval {
				evalEvents++
			}
			return nil
		},
	}
	r.AddDebugger(dbg, rt.HookFlagLine|rt.HookFlagCall|rt.HookFlagReturn)

	evalSrc := `
		local co = coroutine.create(function()
			local a = 1
			coroutine.yield(a + 1)
			return a + 2
		end)
		local ok1, v1 = coroutine.resume(co)
		local ok2, v2 = coroutine.resume(co)
		return ok1 and ok2 and v1 + v2
	`
	clos, err := r.CompileAndLoadLuaChunk("eval_light_co", []byte(evalSrc), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	inEval = true
	leave := r.EnterDebugger()
	val, err := rt.Call1(rt.NewEvalThread(r), rt.FunctionValue(clos))
	leave()
	inEval = false

	if err != nil {
		t.Fatalf("eval failed: %v", err)
	}
	if val != rt.IntValue(5) {
		t.Fatalf("eval result = %v, want 5", val)
	}
	if evalEvents != 0 {
		t.Fatalf("EnterDebugger leaked %d debugger events from light coroutine", evalEvents)
	}
}

// Finding #3: UncatchableError unwinds past pcall, xpcall (without running
// message handler), coroutine.resume, and <close> blocks (without running __close).
func TestHardeningUncatchableErrorUnwindsAll(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	sentinel := testUncatchableErr{msg: "forced debugger exit"}
	dbg := &testDebugger{
		onEvt: func(th *rt.Thread, c rt.Cont, ev rt.DebugEvent, line int32) error {
			if ev == rt.DebugEventLine && line == 10 {
				return sentinel
			}
			return nil
		},
	}
	r.AddDebugger(dbg, rt.HookFlagLine)

	src := `
		msgh_called = false
		close_called = false
		local function inner()
			local closer <close> = setmetatable({}, {
				__close = function()
					close_called = true
				end
			})
			local trigger = 1 -- line 10
			return trigger
		end
		local co = coroutine.create(function()
			return xpcall(function()
				return pcall(inner)
			end, function(e)
				msgh_called = true
				return e
			end)
		end)
		local ok, res = coroutine.resume(co)
		return ok, res
	`
	_, err := runChunk(t, r, "@uncatchable.lua", src)
	if !errors.Is(err, sentinel) {
		t.Fatalf("got err %v, want sentinel %v", err, sentinel)
	}
	if rt.Truth(r.GlobalEnv().Get(rt.StringValue("msgh_called"))) {
		t.Fatal("xpcall message handler must not run on UncatchableError")
	}
	if rt.Truth(r.GlobalEnv().Get(rt.StringValue("close_called"))) {
		t.Fatal("__close handler must not run on UncatchableError")
	}
}

// Finding #4: UnwrapCont exposes inner *LuaCont across metamethod Termination
// frames for debug.getinfo('f'), debug.getlocal, and debug.setlocal.
func TestHardeningUnwrapContMetamethodInspection(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	defer lib.LoadAll(r)()

	src := `
		local seen_fn_ok = false
		local seen_local = nil
		local mt = {
			__add = function(a, b)
				-- Inspect caller frame (outer) across __add Termination boundary
				local lvl = 2
				while true do
					local info = debug.getinfo(lvl, "nf")
					if not info then break end
					if info.name == "outer" then
						seen_fn_ok = (type(info.func) == "function")
						for i = 1, 10 do
							local name, val = debug.getlocal(lvl, i)
							if not name then break end
							if name == "secret" then
								seen_local = val
								debug.setlocal(lvl, i, 999)
							end
						end
						break
					end
					lvl = lvl + 1
				end
				return 42
			end
		}
		local obj = setmetatable({}, mt)
		local function outer()
			local secret = 123
			local r = obj + 1
			return secret, r
		end
		local updated_secret, res = outer()
		return seen_fn_ok and seen_local == 123 and updated_secret == 999 and res == 42
	`
	val, err := runChunk(t, r, "@unwrap.lua", src)
	if err != nil {
		t.Fatalf("runChunk: %v", err)
	}
	if !rt.Truth(val) {
		t.Fatalf("metamethod frame inspection failed, got %v", val)
	}
}

// Finding #5: Nested SuspendAccounting with Millis limit preserves elapsed time
// across nested pauses without double-restoring or underflowing.
func TestHardeningNestedSuspendAccounting(t *testing.T) {
	if !rt.QuotasAvailable {
		t.Skip("quotas disabled")
	}
	r := rt.New(io.Discard)
	r.PushContext(rt.RuntimeContextDef{
		HardLimits: rt.RuntimeResources{Millis: 5000},
	})
	defer r.PopContext()

	resume1 := r.SuspendAccounting()
	time.Sleep(15 * time.Millisecond)
	resume2 := r.SuspendAccounting()
	time.Sleep(15 * time.Millisecond)
	resume2() // inner resume must NOT un-suspend accounting yet
	time.Sleep(15 * time.Millisecond)
	resume1() // outer resume shifts startTime by full ~45ms pause
	resume1() // idempotent second call must be a no-op

	used := r.UsedResources().Millis
	if used > 50 {
		t.Fatalf("UsedResources().Millis = %d after nested SuspendAccounting; expected near 0 (no underflow or double-count)", used)
	}
}

// Finding #6: Lua 5.5 named vararg table (`function f(...args)`) supports
// Varargs(), GetLocal(-i), and SetLocal(-i) (updating both varargs and args[i]).
func TestHardeningNamedVarargInspectionAndMutation(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	defer lib.LoadAll(r)()

	var (
		gotVarargs []rt.Value
		gotNeg1    rt.Value
		gotNeg2    rt.Value
	)
	dbg := &testDebugger{
		onEvt: func(th *rt.Thread, c rt.Cont, ev rt.DebugEvent, line int32) error {
			if ev == rt.DebugEventLine && line == 3 {
				lc, ok := rt.UnwrapCont(c).(*rt.LuaCont)
				if !ok {
					t.Errorf("expected *LuaCont, got %T", c)
					return nil
				}
				gotVarargs = append([]rt.Value(nil), lc.Varargs()...)
				_, v1, ok1 := lc.GetLocal(-1)
				_, v2, ok2 := lc.GetLocal(-2)
				if !ok1 || !ok2 {
					t.Errorf("GetLocal(-1/-2) failed: ok1=%v ok2=%v", ok1, ok2)
				}
				gotNeg1, gotNeg2 = v1, v2
				if _, ok := lc.SetLocal(-2, rt.IntValue(200)); !ok {
					t.Errorf("SetLocal(-2) returned false")
				}
			}
			return nil
		},
	}
	r.AddDebugger(dbg, rt.HookFlagLine)

	src := `local function f(x, ...args)
	local y = x + 1
	return y, args[1], args[2], args.n
end
return f(1, 10, 20)
`
	clos, err := r.CompileAndLoadLuaChunk("@vararg55.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	term := rt.NewTerminationWith(nil, 4, false)
	if err := rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, term); err != nil {
		t.Fatalf("call: %v", err)
	}

	if len(gotVarargs) != 2 || gotVarargs[0] != rt.IntValue(10) || gotVarargs[1] != rt.IntValue(20) {
		t.Fatalf("Varargs() = %v, want [10 20]", gotVarargs)
	}
	if gotNeg1 != rt.IntValue(10) || gotNeg2 != rt.IntValue(20) {
		t.Fatalf("GetLocal(-1/-2) = (%v, %v), want (10, 20)", gotNeg1, gotNeg2)
	}
	if term.Get(1) != rt.IntValue(10) || term.Get(2) != rt.IntValue(200) || term.Get(3) != rt.IntValue(2) {
		t.Fatalf("mutated named varargs return = (%v, %v, %v), want (10, 200, 2)", term.Get(1), term.Get(2), term.Get(3))
	}
}

// Finding #7: Parameters and varargs are already populated on the very first
// line hook inside a function (Receive/ReceiveEtc/MkVarargTable emitted with NoLine).
func TestHardeningEntryLineParamsPopulated(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	defer lib.LoadAll(r)()

	var checked bool
	var paramA, paramB rt.Value
	var vararg0 rt.Value
	dbg := &testDebugger{
		onEvt: func(th *rt.Thread, c rt.Cont, ev rt.DebugEvent, line int32) error {
			if ev == rt.DebugEventLine && line == 2 && !checked {
				checked = true
				lc := rt.UnwrapCont(c).(*rt.LuaCont)
				_, paramA, _ = lc.GetLocal(1)
				_, paramB, _ = lc.GetLocal(2)
				_, vararg0, _ = lc.GetLocal(-1)
			}
			return nil
		},
	}
	r.AddDebugger(dbg, rt.HookFlagLine)

	src := `local function f(a, b, ...)
	local c = a + b
	return c
end
return f(7, 8, 99)
`
	if _, err := runChunk(t, r, "@entry.lua", src); err != nil {
		t.Fatalf("runChunk: %v", err)
	}
	if !checked {
		t.Fatal("first line hook inside f never fired")
	}
	if paramA != rt.IntValue(7) || paramB != rt.IntValue(8) || vararg0 != rt.IntValue(99) {
		t.Fatalf("first-line params/varargs = (%v, %v, %v), want (7, 8, 99)", paramA, paramB, vararg0)
	}
}

// Finding #8: Attaching a debugger mid-run inside a metamethod refreshes
// dbgLineActive in the calling LuaCont frame and reports the right line.
func TestHardeningMidRunAttachInsideMetamethod(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	defer lib.LoadAll(r)()

	var linesAfterAttach []int32
	dbg := &testDebugger{
		onEvt: func(th *rt.Thread, c rt.Cont, ev rt.DebugEvent, line int32) error {
			if ev == rt.DebugEventLine {
				linesAfterAttach = append(linesAfterAttach, line)
			}
			return nil
		},
	}

	r.SetEnvGoFunc(r.GlobalEnv(), "attach_now", func(th *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		r.AddDebugger(dbg, rt.HookFlagLine)
		return c.Next(), nil
	}, 0, false)

	src := `local mt = {
	__add = function(a, b)
		attach_now()
		return 10
	end
}
local x = setmetatable({}, mt)
local y = x + 1
local z = y + 2
return z
`
	val, err := runChunk(t, r, "@midmm.lua", src)
	if err != nil {
		t.Fatalf("runChunk: %v", err)
	}
	if val != rt.IntValue(12) {
		t.Fatalf("val = %v, want 12", val)
	}
	sawLine9 := false
	for _, ln := range linesAfterAttach {
		if ln == 9 {
			sawLine9 = true
		}
	}
	if !sawLine9 {
		t.Fatalf("caller frame did not observe line 9 after mid-run attach inside __add; lines=%v", linesAfterAttach)
	}
}

// Finding #10: debug.getlocal(func, idx) returns real parameter names even
// when parameters are unused.  (Without debug info there are no names.)
func TestHardeningGetLocalFuncUnusedParams(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	defer lib.LoadAll(r)()

	src := `
		local function f(alpha, beta, gamma)
			local body_only = 42
			return body_only
		end
		return debug.getlocal(f, 1), debug.getlocal(f, 2), debug.getlocal(f, 3), debug.getlocal(f, 4)
	`
	clos, err := r.CompileAndLoadLuaChunk("@params.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	term := rt.NewTerminationWith(nil, 4, false)
	if err := rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, term); err != nil {
		t.Fatalf("call: %v", err)
	}
	if term.Get(0) != rt.StringValue("alpha") ||
		term.Get(1) != rt.StringValue("beta") ||
		term.Get(2) != rt.StringValue("gamma") ||
		!term.Get(3).IsNil() {
		t.Fatalf("debug.getlocal(f, 1..4) = (%v, %v, %v, %v), want (alpha, beta, gamma, nil)",
			term.Get(0), term.Get(1), term.Get(2), term.Get(3))
	}
}

// Finding #12: lightthread and protectedCall deliver call/return events to
// Debugger, and protectedCall.DebugInfo() reports What="C", ShortSource="[Go]".
func TestHardeningLightThreadAndProtectedCallDebugEvents(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	var sawLightCall, sawPCallCall, sawPCallRet bool
	var pcallInfo *rt.DebugInfo
	dbg := &testDebugger{
		onEvt: func(th *rt.Thread, c rt.Cont, ev rt.DebugEvent, line int32) error {
			info := c.DebugInfo()
			if th != r.MainThread() && ev == rt.DebugEventCall {
				sawLightCall = true
			}
			if info != nil && info.What == "C" && info.ShortSource == "[Go]" && info.IsVararg {
				if ev == rt.DebugEventCall {
					sawPCallCall = true
					pcallInfo = info
				} else if ev == rt.DebugEventReturn {
					sawPCallRet = true
				}
			}
			return nil
		},
	}
	r.AddDebugger(dbg, rt.HookFlagCall|rt.HookFlagReturn)

	src := `
		local co = coroutine.create(function()
			local ok, v = pcall(function() return 7 end)
			return ok and v
		end)
		local ok, v = coroutine.resume(co)
		return ok and v
	`
	val, err := runChunk(t, r, "@light_pcall.lua", src)
	if err != nil {
		t.Fatalf("runChunk: %v", err)
	}
	if val != rt.IntValue(7) {
		t.Fatalf("val = %v, want 7", val)
	}
	if !sawLightCall {
		t.Fatal("expected DebugEventCall in light coroutine")
	}
	if !sawPCallCall || !sawPCallRet || pcallInfo == nil {
		t.Fatalf("expected protectedCall call/return events with C/[Go] DebugInfo: call=%v ret=%v info=%+v",
			sawPCallCall, sawPCallRet, pcallInfo)
	}
}

// Finding #13: Numeric for-loop variable `i` remains inspectable via
// debug.getlocal when renamed by IR optimizations (copy propagation, which
// debug info runs on functions out of registers).  Without debug info there
// are no locals to inspect.
func TestHardeningNumericForLoopLocalWithCopyPropagation(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()

	src := `
		local seen = {}
		for i = 1, 3 do
			for idx = 1, 10 do
				local name, val = debug.getlocal(1, idx)
				if not name then break end
				if name == "i" then
					seen[#seen + 1] = val
				end
			end
		end
		return #seen == 3 and seen[1] == 1 and seen[2] == 2 and seen[3] == 3
	`
	clos, err := rt.CompileWithLocalsAndCopyPropagation(r, "@forloop.lua", src)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	val, err := rt.Call1(r.MainThread(), rt.FunctionValue(clos))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !rt.Truth(val) {
		t.Fatalf("numeric for-loop local 'i' not inspectable after copy propagation")
	}
}
