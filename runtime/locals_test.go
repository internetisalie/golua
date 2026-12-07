package runtime_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/internetisalie/golua/code"
	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
)

func TestLocalsInspectionAndMutation(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	defer lib.LoadAll(r)()

	if !r.DebugInfoEnabled() {
		t.Fatalf("expected DebugInfoEnabled() == true")
	}

	// Capture active locals at specific lines via a test debugger hook.
	type snap struct {
		locals  []rt.LocalSlot
		varargs []rt.Value
	}
	snaps := make(map[int32]snap)

	dbg := &testDebugger{
		onEvt: func(_ *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error {
			if event != rt.DebugEventLine {
				return nil
			}
			lc, ok := c.(*rt.LuaCont)
			if !ok {
				return nil
			}
			snaps[line] = snap{
				locals:  lc.ActiveLocals(),
				varargs: lc.Varargs(),
			}
			// Mutate boxed local `cap` on line 14 right before reading it on line 15
			// (straight-line code; verifies LowerCellsNoCache).
			if line == 14 {
				for _, s := range lc.ActiveLocals() {
					if s.Name == "cap" {
						lc.SetLocal(s.Index, rt.IntValue(99))
					}
				}
			}
			// Mutate unnamed vararg -2 on line 25 before returning ...
			if line == 25 {
				lc.SetLocal(-2, rt.StringValue("mutated"))
			}
			return nil
		},
	}
	r.AddDebugger(dbg, rt.HookFlagLine)

	src := `local function shadowAndBox(p1, p2)
	local dead = "still-alive-in-debug"
	local x = 10
	do
		local x = 20
		local inner = p1 + p2 + x
		_G.innerCheck = inner
	end
	local cap = 1
	local function getCap() return cap end
	cap = 2
	local before = cap
	local _ = before
	local after = cap
	_G.capChecks = {before, after, getCap()}
	return x
end

local function varargFn(a, ...)
	local first = a
	local _ = first
	local t = {...}
	local _ = t
	-- line 24
	return ...
end

local function namedVarargFn(a, ...args)
	local s = #args
	return a, s, args[1], args[2]
end

local function forLoops()
	local sum = 0
	for i = 1, 3 do
		sum = sum + i
	end
	for k, v in pairs({a = 10}) do
		sum = sum + v
	end
	return sum
end

local r1 = shadowAndBox(3, 4)
local v1, v2, v3 = varargFn("head", "x", "y", "z")
local n1, n2, n3, n4 = namedVarargFn("p", 100, 200)
local fsum = forLoops()
return string.format("%d|%s,%s,%s|%s,%d,%d,%d|%d|%d,%d,%d",
	r1, v1, v2, v3, n1, n2, n3, n4, fsum,
	_G.capChecks[1], _G.capChecks[2], _G.capChecks[3])
`

	val, err := runChunk(t, r, "@locals.lua", src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := "10|x,mutated,z|p,2,100,200|16|2,99,99"
	if got := val.AsString(); got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}

	// Verify line 7 (inside `do` block): both outer x=10 and inner x=20 plus dead local are active!
	s7, ok := snaps[7]
	if !ok {
		t.Fatalf("missing snapshot at line 7")
	}
	var xs []int64
	var sawDead bool
	for _, slot := range s7.locals {
		if slot.Name == "x" {
			xs = append(xs, slot.Value.AsInt())
		}
		if slot.Name == "dead" && slot.Value.AsString() == "still-alive-in-debug" {
			sawDead = true
		}
	}
	if len(xs) != 2 || xs[0] != 10 || xs[1] != 20 {
		t.Fatalf("line 7 shadowed x values = %v, want [10 20] (all locals: %+v)", xs, s7.locals)
	}
	if !sawDead {
		t.Fatalf("expected dead-but-in-scope local 'dead' at line 7, got %+v", s7.locals)
	}

	// Verify line 25 (varargFn): unnamed varargs captured
	s25, ok := snaps[25]
	if !ok {
		t.Fatalf("missing snapshot at line 25")
	}
	if len(s25.varargs) != 3 || s25.varargs[0].AsString() != "x" || s25.varargs[1].AsString() != "y" || s25.varargs[2].AsString() != "z" {
		t.Fatalf("line 25 varargs = %+v, want [x y z]", s25.varargs)
	}

	// Verify line 30 (namedVarargFn): Lua 5.5 named vararg table `args` is a normal local
	s30, ok := snaps[30]
	if !ok {
		t.Fatalf("missing snapshot at line 30")
	}
	var sawArgs bool
	for _, slot := range s30.locals {
		if slot.Name == "args" && slot.Value.Type() == rt.TableType {
			sawArgs = true
		}
	}
	if !sawArgs {
		t.Fatalf("expected named vararg table 'args' at line 30, got %+v", s30.locals)
	}

	// Verify line 36 (numeric for) and line 39 (generic for) loop vars
	s36, ok := snaps[36]
	if !ok {
		t.Fatalf("missing snapshot at line 36")
	}
	var sawForI bool
	for _, slot := range s36.locals {
		if slot.Name == "i" {
			sawForI = true
		}
	}
	if !sawForI {
		t.Fatalf("expected numeric for variable 'i' at line 36, got %+v", s36.locals)
	}

	s39, ok := snaps[39]
	if !ok {
		t.Fatalf("missing snapshot at line 39")
	}
	var sawK, sawV bool
	for _, slot := range s39.locals {
		if slot.Name == "k" && slot.Value.AsString() == "a" {
			sawK = true
		}
		if slot.Name == "v" && slot.Value.AsInt() == 10 {
			sawV = true
		}
	}
	if !sawK || !sawV {
		t.Fatalf("expected generic for variables k='a', v=10 at line 39, got %+v", s39.locals)
	}
}

func TestLocalsDefaultVsDebugInfoDeadVariable(t *testing.T) {
	src := `local function f()
	local dead = 123
	local live = 456
	local _ = live
	return live
end
return f()
`
	inspectDead := func(debugInfo bool) bool {
		r := rt.New(io.Discard)
		r.SetDebugInfo(debugInfo)
		defer lib.LoadAll(r)()
		foundDeadAtReturn := false
		dbg := &testDebugger{
			onEvt: func(_ *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error {
				if event == rt.DebugEventLine && line == 5 {
					if lc, ok := c.(*rt.LuaCont); ok {
						for _, s := range lc.ActiveLocals() {
							if s.Name == "dead" && s.Value.AsInt() == 123 {
								foundDeadAtReturn = true
							}
						}
					}
				}
				return nil
			},
		}
		r.AddDebugger(dbg, rt.HookFlagLine)
		val, err := runChunk(t, r, "@dead.lua", src)
		if err != nil || val.AsInt() != 456 {
			t.Fatalf("debugInfo=%v: val=%v err=%v", debugInfo, val, err)
		}
		return foundDeadAtReturn
	}

	if !inspectDead(true) {
		t.Fatalf("expected dead local to remain inspectable at return under WithDebugInfo()")
	}
	if inspectDead(false) {
		t.Fatalf("expected dead local NOT to be kept live at return in default release mode")
	}
}

func TestDebugVsReleaseExecutionParity(t *testing.T) {
	// Generate a 220-local function to exercise ErrNotEnoughRegisters fallback under WithDebugInfo().
	var bigFunc strings.Builder
	bigFunc.WriteString("local function manyLocals()\n")
	for i := 1; i <= 220; i++ {
		fmt.Fprintf(&bigFunc, "  local v%d = %d\n", i, i)
	}
	bigFunc.WriteString("  local total = 0\n")
	for i := 1; i <= 220; i++ {
		fmt.Fprintf(&bigFunc, "  total = total + v%d\n", i)
	}
	bigFunc.WriteString("  return total\nend\nreturn manyLocals()\n")

	scripts := []struct {
		name string
		src  string
	}{
		{
			name: "closures_upvalues_loops",
			src: `
local funcs = {}
for i = 1, 5 do
	local captured = i * 10
	funcs[i] = function(delta)
		captured = captured + delta
		return captured
	end
end
local acc = 0
for i = 1, 5 do
	acc = acc + funcs[i](i) + funcs[i](1)
end
return acc
`,
		},
		{
			name: "varargs_and_named_varargs",
			src: `
local function sum(...)
	local n = select("#", ...)
	local s = 0
	for i = 1, n do s = s + select(i, ...) end
	return s
end
local function namedSum(bias, ...xs)
	local s = bias
	for i = 1, xs.n do s = s + xs[i] end
	return s
end
return sum(1, 2, 3, 4) + namedSum(10, 5, 6, 7)
`,
		},
		{
			name: "toclose_const_coroutines",
			src: `
local log = {}
local function makeCloser(tag)
	return setmetatable({}, {
		__close = function() log[#log + 1] = tag end
	})
end
local function work()
	local a <const> = 40
	local c1 <close> = makeCloser("c1")
	do
		local c2 <close> = makeCloser("c2")
		coroutine.yield(a + 1)
	end
	return a + 2
end
local co = coroutine.create(work)
local ok1, r1 = coroutine.resume(co)
local ok2, r2 = coroutine.resume(co)
return string.format("%s:%d:%s:%d:%s", tostring(ok1), r1, tostring(ok2), r2, table.concat(log, ","))
`,
		},
		{
			name: "register_pressure_fallback",
			src:  bigFunc.String(),
		},
	}

	run := func(debugInfo bool, name, src string) string {
		var opts []rt.RuntimeOption
		if debugInfo {
			opts = append(opts, rt.WithDebugInfo())
		}
		r := rt.New(io.Discard, opts...)
		defer lib.LoadAll(r)()
		val, err := runChunk(t, r, "@"+name+".lua", src)
		if err != nil {
			t.Fatalf("%s (debugInfo=%v) error: %v", name, debugInfo, err)
		}
		s, ok := val.TryString()
		if ok {
			return s
		}
		if n, ok := val.TryInt(); ok {
			return fmt.Sprintf("%d", n)
		}
		return fmt.Sprintf("%v", val)
	}

	for _, sc := range scripts {
		t.Run(sc.name, func(t *testing.T) {
			rel := run(false, sc.name, sc.src)
			dbg := run(true, sc.name, sc.src)
			if rel != dbg {
				t.Fatalf("parity mismatch: release=%q, debug=%q", rel, dbg)
			}
		})
	}
}

func TestLocalsMarshalRoundTrip(t *testing.T) {
	r := rt.New(io.Discard, rt.WithDebugInfo())
	defer lib.LoadAll(r)()

	src := `local function demo(alpha, beta, ...)
	local gamma = alpha + beta
	local function inner() return gamma end
	return inner(), ...
end
return demo
`
	clos, err := r.CompileAndLoadLuaChunk("@dump.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var buf bytes.Buffer
	if _, err := rt.MarshalConst(&buf, rt.CodeValue(r.RefactorCodeConsts(clos.Code)), 0); err != nil {
		t.Fatalf("MarshalConst: %v", err)
	}
	unmClos, err := r.LoadFromSourceOrCode("@dump.lua", buf.Bytes(), "b", rt.TableValue(r.GlobalEnv()), false)
	if err != nil {
		t.Fatalf("LoadFromSourceOrCode: %v", err)
	}

	origVal, err := rt.Call1(r.MainThread(), rt.FunctionValue(clos))
	if err != nil {
		t.Fatalf("run original: %v", err)
	}
	origDemo := origVal.AsClosure().Code

	unmVal, err := rt.Call1(r.MainThread(), rt.FunctionValue(unmClos))
	if err != nil {
		t.Fatalf("run unmarshalled: %v", err)
	}
	unmDemo := unmVal.AsClosure().Code

	if len(origDemo.Locals()) == 0 {
		t.Fatalf("expected non-empty origDemo.Locals()")
	}
	if len(origDemo.Locals()) != len(unmDemo.Locals()) {
		t.Fatalf("Locals len mismatch: orig=%d, unm=%d", len(origDemo.Locals()), len(unmDemo.Locals()))
	}
	for i := range origDemo.Locals() {
		if origDemo.Locals()[i] != unmDemo.Locals()[i] {
			t.Fatalf("Locals[%d] mismatch: orig=%+v, unm=%+v", i, origDemo.Locals()[i], unmDemo.Locals()[i])
		}
	}

	// Execute unmarshalled demo and verify local inspection works identically.
	var sawGamma bool
	dbg := &testDebugger{
		onEvt: func(_ *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error {
			if event == rt.DebugEventLine && line == 4 {
				if lc, ok := c.(*rt.LuaCont); ok {
					for _, s := range lc.ActiveLocals() {
						if s.Name == "gamma" && s.Value.AsInt() == 30 {
							sawGamma = true
						}
					}
				}
			}
			return nil
		},
	}
	r.AddDebugger(dbg, rt.HookFlagLine)
	res, err := rt.Call1(r.MainThread(), unmVal, rt.IntValue(10), rt.IntValue(20), rt.StringValue("extra"))
	if err != nil || res.AsInt() != 30 {
		t.Fatalf("call unmarshalled demo: res=%v err=%v", res, err)
	}
	if !sawGamma {
		t.Fatalf("expected to inspect boxed local 'gamma'=30 in unmarshalled closure")
	}
}

func TestLocalsChunkSizeMeasurement(t *testing.T) {
	mobdebugPath := filepath.Join("..", "debugger", "mobdebug", "testdata", "mobdebug.lua")
	src, err := os.ReadFile(mobdebugPath)
	if err != nil {
		t.Skipf("mobdebug.lua fixture not found: %v", err)
	}

	var countStats func(u *code.Unit) (numCodes, numLocals, localsBytes, linesBytes int)
	countStats = func(u *code.Unit) (numCodes, numLocals, localsBytes, linesBytes int) {
		linesBytes = len(u.Lines) * 4
		for _, k := range u.Constants {
			if ck, ok := k.(code.Code); ok {
				numCodes++
				numLocals += len(ck.Locals)
				localsBytes += 8 // length prefix
				for _, lv := range ck.Locals {
					localsBytes += 8 + len(lv.Name) + 10
				}
			}
		}
		return
	}

	for _, mode := range []struct {
		name      string
		debugInfo bool
	}{
		{"release", false},
		{"debugInfo", true},
	} {
		var opts []rt.RuntimeOption
		if mode.debugInfo {
			opts = append(opts, rt.WithDebugInfo())
		}
		r := rt.New(io.Discard, opts...)
		unit, _, err := r.CompileLuaChunk("@mobdebug.lua", src)
		if err != nil {
			t.Fatalf("%s compile mobdebug.lua: %v", mode.name, err)
		}
		numCodes, numLocals, localsBytes, linesBytes := countStats(unit)
		clos := r.LoadLuaUnit(unit, rt.TableValue(r.GlobalEnv()))
		var buf bytes.Buffer
		if _, err := rt.MarshalConst(&buf, rt.CodeValue(r.RefactorCodeConsts(clos.Code)), 0); err != nil {
			t.Fatalf("%s MarshalConst: %v", mode.name, err)
		}
		totalBytes := buf.Len()
		pct := 100.0 * float64(localsBytes) / float64(totalBytes)
		t.Logf("mobdebug.lua [%s]: funcs=%d locals=%d localsBytes=%d linesBytes=%d totalChunkBytes=%d (locals=%.1f%% of chunk)",
			mode.name, numCodes, numLocals, localsBytes, linesBytes, totalBytes, pct)
	}
}
