package mobdebug_test

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/internetisalie/golua/ast"
	"github.com/internetisalie/golua/debugger"
	"github.com/internetisalie/golua/debugger/mobdebug"
	"github.com/internetisalie/golua/lib"
	"github.com/internetisalie/golua/ops"
	"github.com/internetisalie/golua/parsing"
	rt "github.com/internetisalie/golua/runtime"
	"github.com/internetisalie/golua/scanner"
)

func findPUCLua(t *testing.T) string {
	t.Helper()
	if env := os.Getenv("PUC_LUA"); env != "" {
		return env
	}
	for _, candidate := range []string{"lua5.5", "lua", "/home/mini/bin/lua", "lua5.4", "lua5.3"} {
		if path, err := exec.LookPath(candidate); err == nil {
			return path
		}
	}
	t.Skip("PUC Lua binary not found in PATH")
	return ""
}

func requireLuaSocket(t *testing.T, luaBin string) {
	t.Helper()
	cmd := exec.Command(luaBin, "-e", `assert(pcall(require, "socket"))`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("LuaSocket not available for %s: %v (%s)", luaBin, err, out)
	}
}

func mobdebugLuaPath(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("testdata", "mobdebug.lua"))
	if err != nil {
		t.Fatalf("abs mobdebug.lua: %v", err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("testdata/mobdebug.lua missing: %v", err)
	}
	return p
}

// TestDifferentialSerpentByteEquality compares golua's pure-Go Serpent
// implementation byte-for-byte against mobdebug.lua v0.805's embedded Serpent
// running under PUC Lua.
func TestDifferentialSerpentByteEquality(t *testing.T) {
	luaBin := findPUCLua(t)
	mdPath := mobdebugLuaPath(t)

	type testCase struct {
		name      string
		luaExpr   string
		mode      string // "dump" or "line"
		luaOpts   string
		goVal     func() rt.Value
		goOpts    mobdebug.SerpentOptions
	}

	dumpNoSparse := mobdebug.DefaultDumpOptions()
	dumpNoSparse.Sparse = false

	dumpSorted := mobdebug.DefaultDumpOptions()
	dumpSorted.SortKeys = true

	lineNoComment := mobdebug.DefaultLineOptions()
	lineNoComment.Comment = 0

	lineMaxLvl1 := mobdebug.DefaultLineOptions()
	lineMaxLvl1.MaxLevel = 1
	lineMaxLvl1.Comment = -1

	lineNoCode := mobdebug.DefaultLineOptions()
	lineNoCode.NoCode = true
	lineNoCode.Comment = 0

	cases := []testCase{
		{
			name:    "nil_dump",
			luaExpr: "nil",
			mode:    "dump",
			luaOpts: "{}",
			goVal:   func() rt.Value { return rt.NilValue },
			goOpts:  mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "bool_true_dump",
			luaExpr: "true",
			mode:    "dump",
			luaOpts: "{}",
			goVal:   func() rt.Value { return rt.BoolValue(true) },
			goOpts:  mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "bool_false_line",
			luaExpr: "false",
			mode:    "line",
			luaOpts: "{comment=false}",
			goVal:   func() rt.Value { return rt.BoolValue(false) },
			goOpts:  lineNoComment,
		},
		{
			name:    "int_pos_dump",
			luaExpr: "42",
			mode:    "dump",
			luaOpts: "{}",
			goVal:   func() rt.Value { return rt.IntValue(42) },
			goOpts:  mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "int_neg_line",
			luaExpr: "-17",
			mode:    "line",
			luaOpts: "{comment=false}",
			goVal:   func() rt.Value { return rt.IntValue(-17) },
			goOpts:  lineNoComment,
		},
		{
			name:    "float_dump",
			luaExpr: "3.5",
			mode:    "dump",
			luaOpts: "{}",
			goVal:   func() rt.Value { return rt.FloatValue(3.5) },
			goOpts:  mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "inf_dump",
			luaExpr: "1/0",
			mode:    "dump",
			luaOpts: "{}",
			goVal:   func() rt.Value { return rt.FloatValue(math.Inf(1)) },
			goOpts:  mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "neg_inf_dump",
			luaExpr: "-1/0",
			mode:    "dump",
			luaOpts: "{}",
			goVal:   func() rt.Value { return rt.FloatValue(math.Inf(-1)) },
			goOpts:  mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "nan_dump",
			luaExpr: "0/0",
			mode:    "dump",
			luaOpts: "{}",
			goVal:   func() rt.Value { return rt.FloatValue(math.NaN()) },
			goOpts:  mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "string_escapes_dump",
			luaExpr: `"a\"b\\c\nd\re\026f\0005\000a"`,
			mode:    "dump",
			luaOpts: "{}",
			goVal:   func() rt.Value { return rt.StringValue("a\"b\\c\nd\re\x1af\x005\x00a") },
			goOpts:  mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "empty_table_dump",
			luaExpr: "{}",
			mode:    "dump",
			luaOpts: "{}",
			goVal:   func() rt.Value { return rt.TableValue(rt.NewTable()) },
			goOpts:  mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "dense_array_dump",
			luaExpr: "{1, 2, 3}",
			mode:    "dump",
			luaOpts: "{}",
			goVal: func() rt.Value {
				return rt.TableValue(rt.NewTableFromSlice([]rt.Value{rt.IntValue(1), rt.IntValue(2), rt.IntValue(3)}))
			},
			goOpts: mobdebug.DefaultDumpOptions(),
		},
		{
			name:    "holey_stack_frame_dump",
			luaExpr: `{nil, "main.lua", 0, 5, "main", "", "/app/main.lua"}`,
			mode:    "dump",
			luaOpts: "{sparse=false}",
			goVal: func() rt.Value {
				return rt.TableValue(rt.NewTableFromSlice([]rt.Value{
					rt.NilValue,
					rt.StringValue("main.lua"),
					rt.IntValue(0),
					rt.IntValue(5),
					rt.StringValue("main"),
					rt.StringValue(""),
					rt.StringValue("/app/main.lua"),
				}))
			},
			goOpts: dumpNoSparse,
		},
		{
			name:    "mixed_sorted_line",
			luaExpr: `{10, 20, foo = 1, ["end"] = 2, ["a b"] = 3, a10 = 10, a2 = 2}`,
			mode:    "line",
			luaOpts: "{comment=false}",
			goVal: func() rt.Value {
				tbl := rt.NewTable()
				tbl.Set(rt.IntValue(1), rt.IntValue(10))
				tbl.Set(rt.IntValue(2), rt.IntValue(20))
				tbl.Set(rt.StringValue("foo"), rt.IntValue(1))
				tbl.Set(rt.StringValue("end"), rt.IntValue(2))
				tbl.Set(rt.StringValue("a b"), rt.IntValue(3))
				tbl.Set(rt.StringValue("a10"), rt.IntValue(10))
				tbl.Set(rt.StringValue("a2"), rt.IntValue(2))
				return rt.TableValue(tbl)
			},
			goOpts: lineNoComment,
		},
		{
			name:    "nested_maxlevel_1_line",
			luaExpr: `{a = {1, 2}}`,
			mode:    "line",
			luaOpts: "{maxlevel=1, comment=true}",
			goVal: func() rt.Value {
				inner := rt.NewTableFromSlice([]rt.Value{rt.IntValue(1), rt.IntValue(2)})
				outer := rt.NewTable()
				outer.Set(rt.StringValue("a"), rt.TableValue(inner))
				return rt.TableValue(outer)
			},
			goOpts: lineMaxLvl1,
		},
		{
			name:    "nocode_func_line",
			luaExpr: `function() end`,
			mode:    "line",
			luaOpts: "{nocode=true, comment=false}",
			goVal: func() rt.Value {
				fn := rt.NewGoFunction(func(*rt.Thread, *rt.GoCont) (rt.Cont, error) { return nil, nil }, "f", 0, false)
				return rt.FunctionValue(fn)
			},
			goOpts: lineNoCode,
		},
		{
			name:    "cyclic_table_dump",
			luaExpr: `(function() local t = {x = 1}; t.self = t; return t end)()`,
			mode:    "dump",
			luaOpts: "{sortkeys=true}",
			goVal: func() rt.Value {
				tbl := rt.NewTable()
				tbl.Set(rt.StringValue("x"), rt.IntValue(1))
				tbl.Set(rt.StringValue("self"), rt.TableValue(tbl))
				return rt.TableValue(tbl)
			},
			goOpts: dumpSorted,
		},
		{
			name:    "exec_wrapped_strings",
			luaExpr: `{"42", "\"hello\"", "{a = 1}"}`,
			mode:    "dump",
			luaOpts: "{sparse=false}",
			goVal: func() rt.Value {
				return rt.TableValue(rt.NewTableFromSlice([]rt.Value{
					rt.StringValue("42"),
					rt.StringValue(`"hello"`),
					rt.StringValue("{a = 1}"),
				}))
			},
			goOpts: dumpNoSparse,
		},
	}

	// Build one PUC Lua driver that loads mobdebug.lua and prints each serialized case.
	var luaScript strings.Builder
	fmt.Fprintf(&luaScript, "local md = dofile(%q)\n", mdPath)
	for i, tc := range cases {
		fn := "md.dump"
		if tc.mode == "line" {
			fn = "md.line"
		}
		fmt.Fprintf(&luaScript, "io.write('CASE_%d_START\\n', %s(%s, %s), '\\nCASE_%d_END\\n')\n", i, fn, tc.luaExpr, tc.luaOpts, i)
	}

	cmd := exec.Command(luaBin, "-e", luaScript.String())
	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("PUC Lua serpent driver failed: %v\n%s", err, outBytes)
	}
	outStr := string(outBytes)

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			startTag := fmt.Sprintf("CASE_%d_START\n", i)
			endTag := fmt.Sprintf("\nCASE_%d_END\n", i)
			si := strings.Index(outStr, startTag)
			ei := strings.Index(outStr, endTag)
			if si < 0 || ei < 0 || ei < si+len(startTag) {
				t.Fatalf("missing delimiters for case %d in output:\n%s", i, outStr)
			}
			want := outStr[si+len(startTag) : ei]

			var got string
			if tc.mode == "line" {
				got = mobdebug.Line(tc.goVal(), tc.goOpts)
			} else {
				got = mobdebug.Dump(tc.goVal(), tc.goOpts)
			}

			// For cases with comments containing pointer addresses (e.g. --[[table: 0x...]]),
			// normalize only the hex pointer address so everything else is compared byte-for-byte.
			if tc.name == "nested_maxlevel_1_line" {
				want = stripTableAddress(want)
				got = stripTableAddress(got)
			}

			if got != want {
				t.Fatalf("byte mismatch vs mobdebug.lua v0.805:\n  got:  %q\n  want: %q", got, want)
			}
		})
	}
}

func stripTableAddress(s string) string {
	for {
		idx := strings.Index(s, "table: 0x")
		if idx < 0 {
			return s
		}
		end := idx + len("table: 0x")
		for end < len(s) && ((s[end] >= '0' && s[end] <= '9') || (s[end] >= 'a' && s[end] <= 'f') || (s[end] >= 'A' && s[end] <= 'F')) {
			end++
		}
		s = s[:idx] + "table: ADDR" + s[end:]
	}
}

// TestDifferentialWireAgainstMobDebugLua runs the exact same MobDebug wire
// session against BOTH real PUC Lua + mobdebug.lua v0.805 and golua's
// mobdebug.Server, asserting identical wire responses (and verifying stock
// mobdebug.lua replies 400 Bad Request to HELLO without closing the socket).
func TestDifferentialWireAgainstMobDebugLua(t *testing.T) {
	luaBin := findPUCLua(t)
	requireLuaSocket(t, luaBin)
	mdPath := mobdebugLuaPath(t)

	dir := t.TempDir()
	// Shared script body executed after mobdebug.start() in PUC Lua and directly in golua.
	// Use identical line numbers for the shared body by putting start() on line 1 in PUC Lua
	// and a blank comment line 1 in golua so every statement line number matches 1-to-1!
	sharedBody := `g = 0
local function add(a, b)
  local s = a + b
  return s
end
local r = add(3, 4)
g = 1
g = 2
result = r + g
`
	pucScriptPath := filepath.Join(dir, "diff.lua")
	goluaScriptPath := filepath.Join(dir, "diff_golua.lua")

	type transcript struct {
		helloReply       string
		loadReply        string
		stackBeforeRunOK bool
		stackBeforeFile  string
		bpPause          string
		execSimple       string
		execMultiline    string
		execErrPrefix    bool
		watchAdd         string
		watchPause       string
		delwInvalid      string
		stepPause        string
		outPause         string
	}

	runController := func(t *testing.T, conn net.Conn, baseDir, scriptName string, expectHelloOK bool) transcript {
		t.Helper()
		c := newTestClient(t, conn)
		defer c.close()

		var tr transcript

		// 1. Live HELLO probe: golua returns 200 OK <serpent>, stock mobdebug.lua returns 400 Bad Request and stays open!
		c.send("HELLO")
		tr.helloReply = c.readLine()
		if expectHelloOK {
			if !strings.HasPrefix(tr.helloReply, "200 OK ") {
				t.Fatalf("golua HELLO = %q, want 200 OK ...", tr.helloReply)
			}
		} else {
			if tr.helloReply != "400 Bad Request" {
				t.Fatalf("mobdebug.lua HELLO = %q, want 400 Bad Request", tr.helloReply)
			}
		}

		// 2. BASEDIR (trailing slash matches Lunar LuaDebuggerController and mobdebug.lua removebasedir)
		if !strings.HasSuffix(baseDir, "/") {
			baseDir += "/"
		}
		c.send("BASEDIR " + baseDir)
		c.expectOK()

		// 3. LOAD 0 -
		c.send("LOAD 0 -")
		tr.loadReply = c.readLine()

		// 4. STACK before RUN (Lunar DEBUG-05 Probe E)
		c.send("STACK")
		stackLine := c.readLine()
		if !strings.HasPrefix(stackLine, "200 OK ") {
			t.Fatalf("STACK before RUN = %q", stackLine)
		}
		stackTbl := parseSerpentLua(t, strings.TrimPrefix(stackLine, "200 OK ")).AsTable()
		if stackTbl.Len() >= 1 {
			tr.stackBeforeRunOK = true
			tr.stackBeforeFile = stackTbl.Get(rt.IntValue(1)).AsTable().Get(rt.IntValue(1)).AsTable().Get(rt.IntValue(2)).AsString()
		}

		// 5. SETB on line 4 (`local s = a + b`) and RUN
		c.send(fmt.Sprintf("SETB %s 4", scriptName))
		c.expectOK()
		c.send("RUN")
		c.expectOK()
		tr.bpPause = c.readLine()

		// 6. EXEC simple & multiline (\r\x0c) & syntax error
		c.send("EXEC return g + 41")
		tr.execSimple = c.readLengthPrefixed("200 OK ")

		c.send("EXEC local k = 6\r\x0creturn k * 7")
		tr.execMultiline = c.readLengthPrefixed("200 OK ")

		c.send("EXEC return (")
		errBody := c.readLengthPrefixed("401 Error in Expression ")
		tr.execErrPrefix = len(errBody) > 0

		// 7. STEP -> line 5 (`return s`), then OUT -> line 8 (`g = 1`)
		c.send("STEP")
		c.expectOK()
		tr.stepPause = c.readLine()

		c.send("OUT")
		c.expectOK()
		tr.outPause = c.readLine()

		// 8. Watch on g == 2
		c.send("SETW g == 2")
		tr.watchAdd = c.readLine()
		c.send("RUN")
		c.expectOK()
		tr.watchPause = c.readLine()

		c.send("DELW 1")
		c.expectOK()
		c.send("DELW 99")
		tr.delwInvalid = c.readLine()

		// 9. DONE
		c.send("DONE")
		return tr
	}

	// --- Run 1: Real PUC Lua + mobdebug.lua v0.805 ---
	lnPUC, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen PUC: %v", err)
	}
	defer lnPUC.Close()
	pucPort := lnPUC.Addr().(*net.TCPAddr).Port

	pucSource := fmt.Sprintf("dofile(%q).start('127.0.0.1', %d)\n%s", mdPath, pucPort, sharedBody)
	if err := os.WriteFile(pucScriptPath, []byte(pucSource), 0644); err != nil {
		t.Fatalf("write puc script: %v", err)
	}

	pucCmd := exec.Command(luaBin, pucScriptPath)
	var pucOut bytes.Buffer
	pucCmd.Stdout = &pucOut
	pucCmd.Stderr = &pucOut
	if err := pucCmd.Start(); err != nil {
		t.Fatalf("start PUC Lua: %v", err)
	}
	_ = lnPUC.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	pucConn, err := lnPUC.Accept()
	if err != nil {
		_ = pucCmd.Process.Kill()
		t.Fatalf("accept PUC Lua mobdebug: %v (output: %s)", err, pucOut.String())
	}
	pucTr := runController(t, pucConn, dir, "diff.lua", false)
	if err := pucCmd.Wait(); err != nil {
		t.Fatalf("PUC Lua exited with error: %v\n%s", err, pucOut.String())
	}

	// --- Run 2: golua debugger.Hub + mobdebug.Server ---
	lnGo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen golua: %v", err)
	}
	defer lnGo.Close()

	goluaSource := "-- start line placeholder\n" + sharedBody
	if err := os.WriteFile(goluaScriptPath, []byte(goluaSource), 0644); err != nil {
		t.Fatalf("write golua script: %v", err)
	}

	r := rt.New(nil)
	cleanup := lib.LoadAll(r)
	defer cleanup()

	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	srv := mobdebug.NewServer(hub)
	defer srv.Close()

	goAccepted := make(chan net.Conn, 1)
	go func() {
		if conn, err := lnGo.Accept(); err == nil {
			goAccepted <- conn
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Connect(ctx, lnGo.Addr().String()); err != nil {
		t.Fatalf("golua Connect: %v", err)
	}
	clos, err := r.CompileAndLoadLuaChunk("@"+goluaScriptPath, []byte(goluaSource), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile golua: %v", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
	}()

	goTr := runController(t, <-goAccepted, dir, "diff_golua.lua", true)
	if err := <-vmDone; err != nil {
		t.Fatalf("golua VM err: %v", err)
	}

	// Normalize script filename for direct comparison.
	norm := func(s string) string { return strings.ReplaceAll(s, "diff_golua.lua", "diff.lua") }

	if !goTr.stackBeforeRunOK || norm(goTr.stackBeforeFile) != "diff.lua" {
		t.Errorf("golua STACK before RUN: ok=%v file=%q, want diff.lua (PUC: ok=%v file=%q)",
			goTr.stackBeforeRunOK, goTr.stackBeforeFile, pucTr.stackBeforeRunOK, pucTr.stackBeforeFile)
	}
	// Note: mobdebug.lua captures sfile in start() before BASEDIR arrives, so it
	// emits the absolute path on LOAD 0 -, whereas golua re-normalizes pausedFile
	// on BASEDIR so it emits the BASEDIR-relative path.
	if norm(goTr.loadReply) != "201 Started diff.lua 2" {
		t.Errorf("golua LOAD reply = %q, want %q", norm(goTr.loadReply), "201 Started diff.lua 2")
	}
	if norm(goTr.loadReply) != strings.ReplaceAll(pucTr.loadReply, dir+"/", "") {
		t.Errorf("LOAD reply mismatch: golua=%q, PUC=%q", norm(goTr.loadReply), pucTr.loadReply)
	}
	if norm(goTr.bpPause) != pucTr.bpPause {
		t.Errorf("SETB pause mismatch: golua=%q, PUC=%q", norm(goTr.bpPause), pucTr.bpPause)
	}
	if goTr.execSimple != pucTr.execSimple {
		t.Errorf("EXEC simple byte mismatch: golua=%q, PUC=%q", goTr.execSimple, pucTr.execSimple)
	}
	if goTr.execMultiline != pucTr.execMultiline {
		t.Errorf("EXEC multiline byte mismatch: golua=%q, PUC=%q", goTr.execMultiline, pucTr.execMultiline)
	}
	if !goTr.execErrPrefix || !pucTr.execErrPrefix {
		t.Errorf("EXEC syntax error mismatch: golua=%v, PUC=%v", goTr.execErrPrefix, pucTr.execErrPrefix)
	}
	if norm(goTr.stepPause) != pucTr.stepPause {
		t.Errorf("STEP pause mismatch: golua=%q, PUC=%q", norm(goTr.stepPause), pucTr.stepPause)
	}
	if norm(goTr.outPause) != pucTr.outPause {
		t.Errorf("OUT pause mismatch: golua=%q, PUC=%q", norm(goTr.outPause), pucTr.outPause)
	}
	if goTr.watchAdd != pucTr.watchAdd {
		t.Errorf("SETW reply mismatch: golua=%q, PUC=%q", goTr.watchAdd, pucTr.watchAdd)
	}
	if norm(goTr.watchPause) != pucTr.watchPause {
		t.Errorf("SETW pause mismatch: golua=%q, PUC=%q", norm(goTr.watchPause), pucTr.watchPause)
	}
	if goTr.delwInvalid != pucTr.delwInvalid {
		t.Errorf("DELW 99 mismatch: golua=%q, PUC=%q", goTr.delwInvalid, pucTr.delwInvalid)
	}
}

// --- Strict Go mirror of Lunar's LuaDebugValueParser.kt & LuaRemoteStack.kt ---
// Mirrors Lunar's exact AST subset:
//   - top-level DoStat containing LocalStat / AssignStat / ReturnStat
//   - expressions: Nil, Bool, Int, Float, String, Table, Function, UnOp (-, not, #, ~), Var (Name / IndexExpr)
// Just like LuaDebugValueParser.kt (evaluateExpression -> log.warn + return null;
// evaluateTableConstructor skips null field values), unsupported expressions are
// recorded in `skipped` instead of crashing the whole table parse, allowing tests
// to assert zero unexpected skips!

type lunarVal struct {
	kind    string // "nil", "bool", "number", "string", "table", "function"
	boolVal bool
	numVal  float64
	strVal  string
	indexed []*lunarVal
	named   map[string]*lunarVal
}

type lunarParser struct {
	skipped []string
}

func lunarParseChunk(code string) (*lunarVal, []string, error) {
	p := &lunarParser{}
	v, err := p.parseChunk(code)
	return v, p.skipped, err
}

func (p *lunarParser) parseChunk(code string) (*lunarVal, error) {
	blk, err := parsing.ParseChunk(scanner.New("lunar_parse", []byte(code)))
	if err != nil {
		return nil, fmt.Errorf("parse chunk %q: %w", code, err)
	}
	if len(blk.Stats) != 1 {
		return nil, fmt.Errorf("expected single do statement, got %d stats in %q", len(blk.Stats), code)
	}
	doStat, ok := blk.Stats[0].(ast.BlockStat)
	if !ok {
		return nil, fmt.Errorf("expected BlockStat (do...end), got %T in %q", blk.Stats[0], code)
	}
	scope := make(map[string]*lunarVal)
	for _, st := range doStat.Stats {
		switch s := st.(type) {
		case ast.LocalStat:
			for i, na := range s.NameAttribs {
				var v *lunarVal
				if i < len(s.Values) {
					v, err = p.evalExpr(s.Values[i], scope)
					if err != nil {
						return nil, err
					}
				} else {
					v = &lunarVal{kind: "nil"}
				}
				if v != nil {
					scope[na.Name.Val] = v
				}
			}
		case ast.AssignStat:
			for i, dst := range s.Dest {
				v, err := p.evalExpr(s.Src[i], scope)
				if err != nil {
					return nil, err
				}
				if name, ok := dst.(ast.Name); ok && v != nil {
					scope[name.Val] = v
				}
			}
		case ast.EmptyStat:
		default:
			return nil, fmt.Errorf("unsupported statement %T in Lunar parser", st)
		}
	}
	if len(doStat.Return) == 1 {
		return p.evalExpr(doStat.Return[0], scope)
	}
	tbl := &lunarVal{kind: "table", named: map[string]*lunarVal{}}
	for _, ex := range doStat.Return {
		v, err := p.evalExpr(ex, scope)
		if err != nil {
			return nil, err
		}
		if v != nil {
			tbl.indexed = append(tbl.indexed, v)
		}
	}
	return tbl, nil
}

func lunarParseExecString(content string) (*lunarVal, []string, error) {
	tbl, skipped, err := lunarParseChunk("do return {" + content + "} end")
	if err != nil {
		return nil, skipped, err
	}
	if len(tbl.indexed) > 0 {
		return tbl.indexed[0], skipped, nil
	}
	return tbl, skipped, nil
}

func (p *lunarParser) evalExpr(ex ast.ExpNode, scope map[string]*lunarVal) (*lunarVal, error) {
	switch e := ex.(type) {
	case ast.Nil:
		return &lunarVal{kind: "nil"}, nil
	case ast.Bool:
		return &lunarVal{kind: "bool", boolVal: e.Val}, nil
	case ast.Int:
		return &lunarVal{kind: "number", numVal: float64(e.Val)}, nil
	case ast.Float:
		return &lunarVal{kind: "number", numVal: e.Val}, nil
	case ast.String:
		return &lunarVal{kind: "string", strVal: string(e.Val)}, nil
	case ast.Function:
		return &lunarVal{kind: "function"}, nil
	case ast.Name:
		if v, ok := scope[e.Val]; ok {
			return v, nil
		}
		return &lunarVal{kind: "nil"}, nil
	case ast.IndexExp:
		base, err := p.evalExpr(e.Coll, scope)
		if err != nil || base == nil {
			return nil, err
		}
		idx, err := p.evalExpr(e.Idx, scope)
		if err != nil || idx == nil {
			return nil, err
		}
		if base.kind != "table" {
			return &lunarVal{kind: "nil"}, nil
		}
		if idx.kind == "number" {
			k := int(idx.numVal)
			if k >= 1 && k <= len(base.indexed) {
				return base.indexed[k-1], nil
			}
			if v, ok := base.named[strconv.Itoa(k)]; ok {
				return v, nil
			}
		} else if idx.kind == "string" {
			if v, ok := base.named[idx.strVal]; ok {
				return v, nil
			}
		}
		return &lunarVal{kind: "nil"}, nil
	case ast.UnOp:
		rv, err := p.evalExpr(e.Operand, scope)
		if err != nil || rv == nil {
			return nil, err
		}
		switch e.Op {
		case ops.OpNeg:
			if rv.kind != "number" {
				return nil, fmt.Errorf("unary - on non-number %s", rv.kind)
			}
			return &lunarVal{kind: "number", numVal: -rv.numVal}, nil
		case ops.OpNot:
			truthy := rv.kind != "nil" && (rv.kind != "bool" || rv.boolVal)
			return &lunarVal{kind: "bool", boolVal: !truthy}, nil
		case ops.OpLen:
			if rv.kind == "table" {
				return &lunarVal{kind: "number", numVal: float64(len(rv.indexed))}, nil
			}
			if rv.kind == "string" {
				return &lunarVal{kind: "number", numVal: float64(len(rv.strVal))}, nil
			}
			return &lunarVal{kind: "number", numVal: 0}, nil
		case ops.OpBitNot:
			if rv.kind != "number" {
				return nil, fmt.Errorf("unary ~ on non-number %s", rv.kind)
			}
			return &lunarVal{kind: "number", numVal: float64(^int64(rv.numVal))}, nil
		default:
			return nil, fmt.Errorf("unsupported unary op %v in Lunar parser", e.Op)
		}
	case *ast.UnOp:
		return p.evalExpr(*e, scope)
	case ast.TableConstructor:
		tbl := &lunarVal{kind: "table", named: map[string]*lunarVal{}}
		for _, f := range e.Fields {
			v, err := p.evalExpr(f.Value, scope)
			if err != nil {
				return nil, err
			}
			if v == nil {
				// Matches Kotlin LuaDebugValueParser.evaluateTableConstructor:
				// if (fieldValue != null) { ... }
				continue
			}
			switch k := f.Key.(type) {
			case ast.NoTableKey:
				tbl.indexed = append(tbl.indexed, v)
			case ast.String:
				tbl.named[string(k.Val)] = v
			case ast.Int:
				tbl.named[strconv.FormatUint(k.Val, 10)] = v
			default:
				kv, err := p.evalExpr(f.Key, scope)
				if err != nil {
					return nil, err
				}
				if kv == nil {
					continue
				}
				if kv.kind == "string" {
					tbl.named[kv.strVal] = v
				} else if kv.kind == "number" {
					tbl.named[strconv.Itoa(int(kv.numVal))] = v
				}
			}
		}
		return tbl, nil
	case *ast.BinOp:
		// Lunar LuaDebugValueParser.kt logs a warning and returns null on BinOp
		// (e.g. Serpent's `1/0 --[[math.huge]]` inside `_ENV.math`).
		p.skipped = append(p.skipped, "BinOp")
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported AST expression %T in Lunar LuaDebugValueParser", ex)
	}
}

// TestLunarParserCompatibilityFixtures feeds live golua STACK and EXEC wire
// replies through Lunar's AST parser subset (LuaDebugValueParser.kt +
// LuaRemoteStack.kt + DEBUG-05 Probe E invariants).
func TestLunarParserCompatibilityFixtures(t *testing.T) {
	r, cleanup := newTestRuntime()
	defer cleanup()

	hub := debugger.NewHub(debugger.Config{BaseDir: "/workspace"})
	hub.Attach("main", r)
	srv := mobdebug.NewServer(hub)
	defer srv.Close()

	if err := srv.Listen("127.0.0.1:0"); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	conn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	client := newTestClient(t, conn)
	defer client.close()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
	if err := srv.WaitForClient(waitCtx); err != nil {
		waitCancel()
		t.Fatalf("WaitForClient: %v", err)
	}
	waitCancel()

	src := `local up_num = -42
local up_str = "hello\nworld"
local up_tbl = {10, 20, x = true, fn = function() end}
local function inner()
  up_num = up_num + 1
  return up_num, up_str, up_tbl
end
res = inner()
`
	clos, err := r.CompileAndLoadLuaChunk("@/workspace/sub/app.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
	}()

	// Probe E (bounded): STACK -- {maxlevel=1} must parse with ZERO skipped expressions.
	client.send("STACK -- {maxlevel=1}")
	boundedLine := client.readLine()
	if !strings.HasPrefix(boundedLine, "200 OK ") {
		t.Fatalf("STACK -- {maxlevel=1} before RUN = %q", boundedLine)
	}
	_, boundedSkipped, err := lunarParseChunk(strings.TrimPrefix(boundedLine, "200 OK "))
	if err != nil || len(boundedSkipped) != 0 {
		t.Fatalf("Lunar parser on STACK -- {maxlevel=1}: err=%v skipped=%v", err, boundedSkipped)
	}

	// Probe E (exact command Lunar sends): plain STACK before RUN.
	client.send("STACK")
	stackLine := client.readLine()
	if !strings.HasPrefix(stackLine, "200 OK ") {
		t.Fatalf("STACK before RUN = %q", stackLine)
	}
	stackVal, skipped, err := lunarParseChunk(strings.TrimPrefix(stackLine, "200 OK "))
	if err != nil {
		t.Fatalf("Lunar parser rejected golua STACK before RUN: %v", err)
	}
	// The only BinOp expected in full STACK is math.huge (1/0) inside _ENV.math.
	if len(skipped) > 1 {
		t.Errorf("unexpected skipped expressions in full STACK: %v", skipped)
	}
	if len(stackVal.indexed) < 1 {
		t.Fatalf("expected >= 1 stack entry, got 0")
	}
	frame0 := stackVal.indexed[0].indexed[0]
	if frame0.indexed[0].kind != "nil" {
		t.Errorf("main frame [0] name kind = %s, want nil", frame0.indexed[0].kind)
	}
	if frame0.indexed[1].strVal != "sub/app.lua" {
		t.Errorf("Probe E frame [1] file = %q, want sub/app.lua", frame0.indexed[1].strVal)
	}
	if int(frame0.indexed[3].numVal) != 1 {
		t.Errorf("Probe E frame [3] line = %v, want 1", frame0.indexed[3].numVal)
	}
	if frame0.indexed[6].strVal != "/workspace/sub/app.lua" {
		t.Errorf("frame [6] short_src/path = %q, want /workspace/sub/app.lua", frame0.indexed[6].strVal)
	}

	// Break inside inner() line 5 and check STACK upvalues + EXEC replies under Lunar's parser.
	client.send("SETB sub/app.lua 5")
	client.expectOK()
	client.send("RUN")
	client.expectOK()
	if got := client.readLine(); got != "202 Paused sub/app.lua 5" {
		t.Fatalf("pause = %q, want 202 Paused sub/app.lua 5", got)
	}

	client.send("STACK")
	stackLine = client.readLine()
	stackVal, skipped, err = lunarParseChunk(strings.TrimPrefix(stackLine, "200 OK "))
	if err != nil {
		t.Fatalf("Lunar parser rejected golua STACK inside inner(): %v", err)
	}
	if len(skipped) > 1 {
		t.Errorf("unexpected skipped expressions in inner STACK: %v", skipped)
	}
	innerEntry := stackVal.indexed[0]
	innerFrame := innerEntry.indexed[0]
	innerUps := innerEntry.indexed[2]
	if innerFrame.indexed[0].strVal != "inner" {
		t.Errorf("inner frame name = %q, want inner", innerFrame.indexed[0].strVal)
	}
	if innerUps.named["up_num"].indexed[0].numVal != -42 || innerUps.named["up_num"].indexed[1].strVal != "-42" {
		t.Errorf("Lunar upvalue up_num = %+v", innerUps.named["up_num"])
	}
	if innerUps.named["up_str"].indexed[0].strVal != "hello\nworld" {
		t.Errorf("Lunar upvalue up_str = %q", innerUps.named["up_str"].indexed[0].strVal)
	}
	if innerUps.named["up_tbl"].indexed[0].named["fn"].kind != "function" {
		t.Errorf("Lunar upvalue up_tbl.fn kind = %s, want function", innerUps.named["up_tbl"].indexed[0].named["fn"].kind)
	}

	// EXEC fixtures parsed with Lunar's two-stage parseChunk + parseStringAsLuaValue.
	execChecks := []struct {
		expr     string
		wantKind string
		check    func(*testing.T, *lunarVal)
	}{
		{"return 42", "number", func(t *testing.T, v *lunarVal) {
			if v.numVal != 42 {
				t.Errorf("got %v, want 42", v.numVal)
			}
		}},
		{"return -42", "number", func(t *testing.T, v *lunarVal) {
			if v.numVal != -42 {
				t.Errorf("got %v, want -42", v.numVal)
			}
		}},
		{`return "hello"`, "string", func(t *testing.T, v *lunarVal) {
			if v.strVal != "hello" {
				t.Errorf("got %q, want hello", v.strVal)
			}
		}},
		{"return nil", "nil", func(t *testing.T, v *lunarVal) {}},
		{"return true", "bool", func(t *testing.T, v *lunarVal) {
			if !v.boolVal {
				t.Errorf("got false, want true")
			}
		}},
		{"return false", "bool", func(t *testing.T, v *lunarVal) {
			if v.boolVal {
				t.Errorf("got true, want false")
			}
		}},
		{"return {1, 2, 3}", "table", func(t *testing.T, v *lunarVal) {
			if len(v.indexed) != 3 || v.indexed[2].numVal != 3 {
				t.Errorf("unexpected table: %+v", v)
			}
		}},
		{`return {x = 42, y = "hello"}`, "table", func(t *testing.T, v *lunarVal) {
			if v.named["x"].numVal != 42 || v.named["y"].strVal != "hello" {
				t.Errorf("unexpected named table: %+v", v.named)
			}
		}},
		{"return up_tbl", "table", func(t *testing.T, v *lunarVal) {
			if len(v.indexed) != 2 || v.named["fn"].kind != "function" {
				t.Errorf("unexpected up_tbl: %+v", v)
			}
		}},
	}

	for _, ec := range execChecks {
		client.send("EXEC " + ec.expr)
		outerPayload := client.readLengthPrefixed("200 OK ")
		outerTbl, outerSkipped, err := lunarParseChunk(outerPayload)
		if err != nil || len(outerSkipped) != 0 {
			t.Fatalf("Lunar parseChunk failed on EXEC %q payload %q: err=%v skipped=%v", ec.expr, outerPayload, err, outerSkipped)
		}
		if len(outerTbl.indexed) != 1 || outerTbl.indexed[0].kind != "string" {
			t.Fatalf("EXEC %q outer table unexpected: %+v", ec.expr, outerTbl)
		}
		innerVal, innerSkipped, err := lunarParseExecString(outerTbl.indexed[0].strVal)
		if err != nil || len(innerSkipped) != 0 {
			t.Fatalf("Lunar parseStringAsLuaValue failed on EXEC %q inner %q: err=%v skipped=%v", ec.expr, outerTbl.indexed[0].strVal, err, innerSkipped)
		}
		if innerVal.kind != ec.wantKind {
			t.Fatalf("EXEC %q kind = %s, want %s", ec.expr, innerVal.kind, ec.wantKind)
		}
		ec.check(t, innerVal)
	}

	client.send("DONE")
	if err := <-vmDone; err != nil {
		t.Fatalf("VM err: %v", err)
	}
}

// TestDifferentialSteppingLineSequenceAgainstPUCLua compares the line-event
// sequence while stepping through representative scripts against PUC Lua.
func TestDifferentialSteppingLineSequenceAgainstPUCLua(t *testing.T) {
	luaBin := findPUCLua(t)

	scripts := []struct {
		name      string
		src       string
		wantExact bool
	}{
		{
			name: "conditionals",
			src: `local x = 2
local y = 0
if x == 1 then
  y = 10
elseif x == 2 then
  y = 20
else
  y = 30
end
return y
`,
		},
		{
			name:      "numeric_for_and_nested",
			wantExact: true,
			src: `local sum = 0
for i = 1, 3 do
  for j = 1, 2 do
    sum = sum + i * j
  end
end
return sum
`,
		},
		{
			name: "generic_for_ipairs",
			src: `local t = {10, 20, 30}
local total = 0
for _, v in ipairs(t) do
  total = total + v
end
return total
`,
		},
		{
			name: "closure_calls",
			src: `local function make(n)
  return function(k)
    return n + k
  end
end
local f = make(5)
local a = f(3)
local b = f(7)
return a + b
`,
		},
	}

	dir := t.TempDir()
	for _, sc := range scripts {
		t.Run(sc.name, func(t *testing.T) {
			path := filepath.Join(dir, sc.name+".lua")
			if err := os.WriteFile(path, []byte(sc.src), 0644); err != nil {
				t.Fatalf("write: %v", err)
			}

			// Collect PUC Lua line sequence via debug.sethook(fn, "l").
			driver := fmt.Sprintf(`
local fn = assert(loadfile(%q))
local lines = {}
debug.sethook(function(_, line)
  local info = debug.getinfo(2, "S")
  if info and info.source == "@" .. %q then
    lines[#lines+1] = tostring(line)
  end
end, "l")
fn()
debug.sethook()
io.write(table.concat(lines, ","))
`, path, path)
			out, err := exec.Command(luaBin, "-e", driver).CombinedOutput()
			if err != nil {
				t.Fatalf("PUC Lua failed: %v (%s)", err, out)
			}
			pucLines := strings.TrimSpace(string(out))

			// Collect golua stepping line sequence via debugger.Hub StepInto in both
			// release (default) and WithDebugInfo() compilation modes.
			for _, mode := range []struct {
				name      string
				debugInfo bool
			}{
				{"release", false},
				{"debugInfo", true},
			} {
				t.Run(mode.name, func(t *testing.T) {
					var opts []rt.RuntimeOption
					if mode.debugInfo {
						opts = append(opts, rt.WithDebugInfo())
					}
					r := rt.New(nil, opts...)
					cleanup := lib.LoadAll(r)
					defer cleanup()
					hub := debugger.NewHub(debugger.Config{BaseDir: dir})
					hub.Attach("main", r)
					hub.BeginSession(true)

					clos, err := r.CompileAndLoadLuaChunk("@"+path, []byte(sc.src), rt.TableValue(r.GlobalEnv()))
					if err != nil {
						t.Fatalf("compile golua: %v", err)
					}
					done := make(chan error, 1)
					go func() {
						done <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
					}()

					var goLines []string
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					for {
						select {
						case ev := <-hub.Events():
							goLines = append(goLines, strconv.Itoa(int(ev.Line)))
							_ = hub.StepInto(0)
						case err := <-done:
							if err != nil {
								t.Fatalf("golua err: %v", err)
							}
							goto finished
						case <-ctx.Done():
							t.Fatal("timed out stepping script")
						}
					}
				finished:
					hub.Done()
					gotLines := strings.Join(goLines, ",")
					// Log exact comparison (documents compiler line-table differences such as
					// PUC Lua attributing CLOSURE/TFORLOOP to closing `end` lines vs golua
					// attributing them to the `function`/`for` header lines).
					t.Logf("PUC lines:         %s", pucLines)
					t.Logf("golua[%s] lines: %s", mode.name, gotLines)
					if len(goLines) == 0 {
						t.Fatal("golua produced zero line events")
					}
					if sc.wantExact && gotLines != pucLines {
						t.Errorf("exact line sequence mismatch: golua=%s, PUC=%s", gotLines, pucLines)
					}
					// Every non-`end` executable statement line visited by PUC Lua must also
					// be visited by golua.
					srcLines := strings.Split(sc.src, "\n")
					pucUnique := uniqueSet(strings.Split(pucLines, ","))
					goUnique := uniqueSet(goLines)
					for ln := range pucUnique {
						n, err := strconv.Atoi(ln)
						if err == nil && n >= 1 && n <= len(srcLines) && strings.TrimSpace(srcLines[n-1]) == "end" {
							continue // PUC Lua attributes CLOSURE / TFORLOOP to `end` lines; golua uses the header line.
						}
						if !goUnique[ln] {
							t.Errorf("executable line %s visited by PUC Lua (%s) was skipped by golua (%s)", ln, pucLines, gotLines)
						}
					}
				})
			}
		})
	}
}

func uniqueSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, it := range items {
		if it != "" {
			m[it] = true
		}
	}
	return m
}

// TestWireCoroutineResumeAndYield tests MobDebug wire-level stepping across
// coroutine.resume and coroutine.yield for both light and goroutine coroutines.
func TestWireCoroutineResumeAndYield(t *testing.T) {
	for _, heavy := range []bool{false, true} {
		name := "light"
		if heavy {
			name = "goroutine"
		}
		t.Run(name, func(t *testing.T) {
			r, cleanup := newTestRuntime()
			defer cleanup()
			if heavy {
				// Without NoYieldAcross, calling this inside a coroutine promotes it to a goroutine thread.
				r.SetEnvGoFunc(r.GlobalEnv(), "touch", func(_ *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
					return c.Next(), nil
				}, 0, false)
			} else {
				r.SetEnvGoFunc(r.GlobalEnv(), "touch", func(_ *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
					return c.Next(), nil
				}, 0, false, rt.NoYieldAcross)
			}

			hub := debugger.NewHub(debugger.Config{})
			hub.Attach("main", r)
			srv := mobdebug.NewServer(hub)
			defer srv.Close()

			if err := srv.Listen("127.0.0.1:0"); err != nil {
				t.Fatalf("Listen: %v", err)
			}
			conn, err := net.Dial("tcp", srv.Addr())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			client := newTestClient(t, conn)
			defer client.close()
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := srv.WaitForClient(waitCtx); err != nil {
				waitCancel()
				t.Fatalf("WaitForClient: %v", err)
			}
			waitCancel()

			src := `local co = coroutine.create(function()
  touch()
  local a = 10
  coroutine.yield(a)
  local b = a + 5
  return b
end)
local ok1, v1 = coroutine.resume(co)
local after1 = v1 + 1
local ok2, v2 = coroutine.resume(co)
result = after1 + v2
`
			clos, err := r.CompileAndLoadLuaChunk("@coro.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			vmDone := make(chan error, 1)
			go func() {
				vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
			}()

			// Break on line 8 (`coroutine.resume(co)`), then OVER across resume -> pauses on line 9!
			client.send("SETB coro.lua 8")
			client.expectOK()
			client.send("RUN")
			client.expectOK()
			if got := client.readLine(); got != "202 Paused coro.lua 8" {
				t.Fatalf("pause 1 = %q, want 202 Paused coro.lua 8", got)
			}
			client.send("OVER")
			client.expectOK()
			if got := client.readLine(); got != "202 Paused coro.lua 9" {
				t.Fatalf("OVER across resume = %q, want 202 Paused coro.lua 9", got)
			}

			// Now test stepping OVER a coroutine.yield inside a second coroutine!
			client.send("DONE")
			if err := <-vmDone; err != nil {
				t.Fatalf("VM err: %v", err)
			}
			if got := r.GlobalEnv().Get(rt.StringValue("result")).AsInt(); got != 26 {
				t.Fatalf("result = %d, want 26", got)
			}
		})
	}

	// Second part: OVER and OUT hitting coroutine.yield pause in the resumer right after resume returns.
	for _, cmdName := range []string{"OVER", "OUT"} {
		t.Run("yield_"+cmdName, func(t *testing.T) {
			r, cleanup := newTestRuntime()
			defer cleanup()

			hub := debugger.NewHub(debugger.Config{})
			hub.Attach("main", r)
			srv := mobdebug.NewServer(hub)
			defer srv.Close()

			if err := srv.Listen("127.0.0.1:0"); err != nil {
				t.Fatalf("Listen: %v", err)
			}
			conn, err := net.Dial("tcp", srv.Addr())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			client := newTestClient(t, conn)
			defer client.close()
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 3*time.Second)
			if err := srv.WaitForClient(waitCtx); err != nil {
				waitCancel()
				t.Fatalf("WaitForClient: %v", err)
			}
			waitCancel()

			src := `local co = coroutine.create(function()
  local a = 10
  coroutine.yield(a)
  return a + 1
end)
local ok, v = coroutine.resume(co)
after_yield = v + 2
`
			clos, err := r.CompileAndLoadLuaChunk("@yield.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			vmDone := make(chan error, 1)
			go func() {
				vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
			}()

			// Break right on line 3 (`coroutine.yield(a)`), then issue OVER/OUT -> pauses on line 7 in resumer!
			client.send("SETB yield.lua 3")
			client.expectOK()
			client.send("RUN")
			client.expectOK()
			if got := client.readLine(); got != "202 Paused yield.lua 3" {
				t.Fatalf("pause on yield = %q, want 202 Paused yield.lua 3", got)
			}
			client.send(cmdName)
			client.expectOK()
			if got := client.readLine(); got != "202 Paused yield.lua 7" {
				t.Fatalf("%s across yield = %q, want 202 Paused yield.lua 7", cmdName, got)
			}
			client.send("DONE")
			if err := <-vmDone; err != nil {
				t.Fatalf("VM err: %v", err)
			}
			if got := r.GlobalEnv().Get(rt.StringValue("after_yield")).AsInt(); got != 12 {
				t.Fatalf("after_yield = %d, want 12", got)
			}
		})
	}
}

// TestDifferentialLocalsAndExecAgainstMobDebugLua compares STACK local variable
// tables (parameters, shadowed locals, varargs) and EXEC local reads/mutations
// between golua (with rt.WithDebugInfo()) and stock mobdebug.lua v0.805 on PUC Lua,
// and verifies Lunar's LuaDebugValueParser parses golua's STACK payload cleanly.
func TestDifferentialLocalsAndExecAgainstMobDebugLua(t *testing.T) {
	luaBin := findPUCLua(t)
	requireLuaSocket(t, luaBin)
	mdPath := mobdebugLuaPath(t)

	dir := t.TempDir()
	sharedBody := `local function work(a, ...)
  local x = 10
  do
    local x = 20
    local sum = a + x
    _G.out_sum = sum
  end
  _G.out_outer = x
  return ...
end
local v1, v2 = work(5, "alpha", "beta")
_G.out_va = v1 .. "," .. v2
`
	pucPath := filepath.Join(dir, "locals_diff.lua")
	goPath := filepath.Join(dir, "locals_diff_golua.lua")

	type localsResult struct {
		locals    map[string]string
		execRead  string
		finalOut  string
		stackCode string
	}

	runSession := func(t *testing.T, conn net.Conn, baseDir, scriptName string) localsResult {
		t.Helper()
		c := newTestClient(t, conn)
		defer c.close()

		if !strings.HasSuffix(baseDir, "/") {
			baseDir += "/"
		}
		c.send("BASEDIR " + baseDir)
		c.expectOK()
		// Break on line 6 (`local sum = a + x`) inside the `do` block (line 1 is start()/comment).
		c.send("SETB " + scriptName + " 6")
		c.expectOK()
		c.send("RUN")
		c.expectOK()
		if got := c.readLine(); got != "202 Paused "+scriptName+" 6" {
			t.Fatalf("pause = %q, want 202 Paused %s 6", got, scriptName)
		}

		c.send("STACK -- {maxlevel=1}")
		stackLine := c.readLine()
		if !strings.HasPrefix(stackLine, "200 OK ") {
			t.Fatalf("STACK = %q", stackLine)
		}
		stackCode := strings.TrimPrefix(stackLine, "200 OK ")
		stackTbl := parseSerpentLua(t, stackCode).AsTable()
		frame1 := stackTbl.Get(rt.IntValue(1)).AsTable()
		localsTbl := frame1.Get(rt.IntValue(2)).AsTable()
		gotLocals := make(map[string]string)
		for _, key := range []string{"a", "x", "(vararg 1)", "(vararg 2)"} {
			entry := localsTbl.Get(rt.StringValue(key))
			if entry.Type() == rt.TableType {
				gotLocals[key] = entry.AsTable().Get(rt.IntValue(2)).AsString()
			}
		}

		c.send("EXEC return a, x, ...")
		execRead := c.readLengthPrefixed("200 OK ")

		// Mutate inner x -> 200 and parameter a -> 50 via EXEC
		c.send("EXEC a = 50; x = 200")
		_ = c.readLengthPrefixed("200 OK ")

		// Break on line 13 (`_G.out_va = ...`) after work returns to verify final globals
		c.send("SETB " + scriptName + " 13")
		c.expectOK()
		c.send("RUN")
		c.expectOK()
		if got := c.readLine(); got != "202 Paused "+scriptName+" 13" {
			t.Fatalf("pause 2 = %q, want 202 Paused %s 13", got, scriptName)
		}
		c.send("EXEC return _G.out_sum, _G.out_outer")
		finalOut := c.readLengthPrefixed("200 OK ")

		c.send("DONE")
		return localsResult{
			locals:    gotLocals,
			execRead:  execRead,
			finalOut:  finalOut,
			stackCode: stackCode,
		}
	}

	// 1. Run PUC Lua + mobdebug.lua v0.805
	lnPUC, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen PUC: %v", err)
	}
	defer lnPUC.Close()
	_, portStr, _ := net.SplitHostPort(lnPUC.Addr().String())

	pucSrc := fmt.Sprintf("local md = dofile(%q); md.start('127.0.0.1', %s)\n%s", mdPath, portStr, sharedBody)
	if err := os.WriteFile(pucPath, []byte(pucSrc), 0644); err != nil {
		t.Fatalf("write PUC script: %v", err)
	}
	cmd := exec.Command(luaBin, pucPath)
	var pucOut bytes.Buffer
	cmd.Stdout = &pucOut
	cmd.Stderr = &pucOut
	if err := cmd.Start(); err != nil {
		t.Fatalf("start PUC Lua: %v", err)
	}
	_ = lnPUC.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	pucConn, err := lnPUC.Accept()
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("accept PUC: %v (output: %s)", err, pucOut.String())
	}
	pucRes := runSession(t, pucConn, dir, "locals_diff.lua")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("PUC exited with error: %v (output: %s)", err, pucOut.String())
	}

	// 2. Run golua with rt.WithDebugInfo()
	lnGo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen golua: %v", err)
	}
	defer lnGo.Close()

	goSrc := "-- header line\n" + sharedBody
	if err := os.WriteFile(goPath, []byte(goSrc), 0644); err != nil {
		t.Fatalf("write golua script: %v", err)
	}
	r := rt.New(nil, rt.WithDebugInfo())
	cleanup := lib.LoadAll(r)
	defer cleanup()

	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	srv := mobdebug.NewServer(hub)
	defer srv.Close()

	goAccepted := make(chan net.Conn, 1)
	go func() {
		if conn, err := lnGo.Accept(); err == nil {
			goAccepted <- conn
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Connect(ctx, lnGo.Addr().String()); err != nil {
		t.Fatalf("golua Connect: %v", err)
	}
	clos, err := r.CompileAndLoadLuaChunk("@"+goPath, []byte(goSrc), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile golua: %v", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
	}()
	goRes := runSession(t, <-goAccepted, dir, "locals_diff_golua.lua")
	if err := <-vmDone; err != nil {
		t.Fatalf("golua VM err: %v", err)
	}

	// Verify exact parity between golua and PUC Lua + mobdebug.lua v0.805!
	for _, key := range []string{"a", "x", "(vararg 1)", "(vararg 2)"} {
		if goRes.locals[key] != pucRes.locals[key] || goRes.locals[key] == "" {
			t.Errorf("STACK local %q mismatch: golua=%q, PUC=%q", key, goRes.locals[key], pucRes.locals[key])
		}
	}
	if goRes.execRead != pucRes.execRead {
		t.Errorf("EXEC return a, x, ... mismatch: golua=%q, PUC=%q", goRes.execRead, pucRes.execRead)
	}
	if goRes.finalOut != pucRes.finalOut {
		t.Errorf("EXEC mutated out_sum/out_outer mismatch: golua=%q, PUC=%q", goRes.finalOut, pucRes.finalOut)
	}

	// Verify Lunar's LuaDebugValueParser parses golua's STACK-with-locals payload with 0 skips!
	if _, skipped, err := lunarParseChunk(goRes.stackCode); err != nil || len(skipped) > 0 {
		t.Errorf("Lunar parser failed on STACK-with-locals: err=%v skipped=%v payload=%s", err, skipped, goRes.stackCode)
	}
}

