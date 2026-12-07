package mobdebug

import (
	"math"
	"strings"
	"testing"

	rt "github.com/internetisalie/golua/runtime"
)

func evalSerpentDump(t *testing.T, code string) rt.Value {
	t.Helper()
	r := rt.New(nil)
	clos, err := r.CompileAndLoadLuaChunk("serpent_test", []byte(code), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("failed to compile Serpent output %q: %v", code, err)
	}
	term := rt.NewTerminationWith(nil, 1, false)
	if err := rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, term); err != nil {
		t.Fatalf("failed to execute Serpent output %q: %v", code, err)
	}
	return term.Get(0)
}

func TestSerpentPrimitivesAndStrings(t *testing.T) {
	dumpOpts := DefaultDumpOptions()
	lineOpts := DefaultLineOptions()
	lineOpts.Comment = 0

	cases := []struct {
		name     string
		val      rt.Value
		wantDump string
		wantLine string
	}{
		{"nil", rt.NilValue, "do local _=nil;return _;end", "nil"},
		{"true", rt.BoolValue(true), "do local _=true;return _;end", "true"},
		{"false", rt.BoolValue(false), "do local _=false;return _;end", "false"},
		{"int", rt.IntValue(42), "do local _=42;return _;end", "42"},
		{"neg_int", rt.IntValue(-7), "do local _=-7;return _;end", "-7"},
		{"float", rt.FloatValue(3.5), "do local _=3.5;return _;end", "3.5"},
		{"inf", rt.FloatValue(math.Inf(1)), "do local _=1/0 --[[math.huge]];return _;end", "1/0 --[[math.huge]]"},
		{"neg_inf", rt.FloatValue(math.Inf(-1)), "do local _=-1/0 --[[-math.huge]];return _;end", "-1/0 --[[-math.huge]]"},
		{"nan", rt.FloatValue(math.NaN()), "do local _=0/0;return _;end", "0/0"},
		{"plain_str", rt.StringValue("hello"), `do local _="hello";return _;end`, `"hello"`},
		{"escaped_str", rt.StringValue("a\"b\\c\nd\re\x1af"), `do local _="a\"b\\c\nd\13e\26f";return _;end`, `"a\"b\\c\nd\13e\26f"`},
		{"ctrl_before_digit", rt.StringValue("\x005\x00a"), `do local _="\0005\0a";return _;end`, `"\0005\0a"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDump := Dump(tc.val, dumpOpts)
			if gotDump != tc.wantDump {
				t.Errorf("Dump(%s) = %q, want %q", tc.name, gotDump, tc.wantDump)
			}
			gotLine := Line(tc.val, lineOpts)
			if gotLine != tc.wantLine {
				t.Errorf("Line(%s) = %q, want %q", tc.name, gotLine, tc.wantLine)
			}
			res := evalSerpentDump(t, gotDump)
			if tc.val.Type() == rt.FloatType && math.IsNaN(tc.val.AsFloat()) {
				if res.Type() != rt.FloatType || !math.IsNaN(res.AsFloat()) {
					t.Errorf("round-trip NaN got %v", res)
				}
			} else if res != tc.val {
				t.Errorf("round-trip %s: got %v, want %v", tc.name, res, tc.val)
			}
		})
	}
}

func TestSerpentTablesAndStackFrame(t *testing.T) {
	// Dense array
	dense := rt.NewTableFromSlice([]rt.Value{rt.IntValue(1), rt.IntValue(2), rt.IntValue(3)})
	if got, want := Dump(rt.TableValue(dense), DefaultDumpOptions()), "do local _={1,2,3};return _;end"; got != want {
		t.Fatalf("dense dump = %q, want %q", got, want)
	}

	// Holey STACK frame: {nil, "main.lua", 0, 5, "main", "", "main.lua"}
	frame := rt.NewTableFromSlice([]rt.Value{
		rt.NilValue,
		rt.StringValue("main.lua"),
		rt.IntValue(0),
		rt.IntValue(5),
		rt.StringValue("main"),
		rt.StringValue(""),
		rt.StringValue("main.lua"),
	})
	opts := DefaultDumpOptions()
	opts.Sparse = false
	gotFrame := Dump(rt.TableValue(frame), opts)
	wantFrame := `do local _={nil,"main.lua",0,5,"main","","main.lua"};return _;end`
	if gotFrame != wantFrame {
		t.Fatalf("holey stack frame dump = %q, want %q", gotFrame, wantFrame)
	}
	res := evalSerpentDump(t, gotFrame).AsTable()
	if res.Get(rt.IntValue(2)).AsString() != "main.lua" || res.Get(rt.IntValue(4)).AsInt() != 5 {
		t.Fatalf("round-trip stack frame mismatch: [2]=%v [4]=%v", res.Get(rt.IntValue(2)), res.Get(rt.IntValue(4)))
	}

	// Keyword keys, non-ident keys, and alphanumeric sorting
	m := rt.NewTable()
	m.Set(rt.StringValue("foo"), rt.IntValue(1))
	m.Set(rt.StringValue("end"), rt.IntValue(2))
	m.Set(rt.StringValue("a b"), rt.IntValue(3))
	m.Set(rt.StringValue("a10"), rt.IntValue(10))
	m.Set(rt.StringValue("a2"), rt.IntValue(2))
	lineOpts := DefaultLineOptions()
	lineOpts.Comment = 0
	gotMap := Line(rt.TableValue(m), lineOpts)
	wantMap := `{["a b"] = 3, a2 = 2, a10 = 10, ["end"] = 2, foo = 1}`
	if gotMap != wantMap {
		t.Fatalf("sorted map Line = %q, want %q", gotMap, wantMap)
	}
}

func TestSerpentCyclesAndSharedRefs(t *testing.T) {
	// Self-referencing table
	cyc := rt.NewTable()
	cyc.Set(rt.StringValue("x"), rt.IntValue(1))
	cyc.Set(rt.StringValue("self"), rt.TableValue(cyc))

	dumpOpts := DefaultDumpOptions()
	dumpOpts.SortKeys = true
	dumped := Dump(rt.TableValue(cyc), dumpOpts)
	val := evalSerpentDump(t, dumped).AsTable()
	if val.Get(rt.StringValue("x")).AsInt() != 1 {
		t.Fatalf("cycle x = %v, want 1", val.Get(rt.StringValue("x")))
	}
	if val.Get(rt.StringValue("self")).AsTable() != val {
		t.Fatalf("cycle self reference not restored: %q", dumped)
	}

	// Line format warns about skipped shared/self-references when comment != 0
	lineOpts := DefaultLineOptions()
	lined := Line(rt.TableValue(cyc), lineOpts)
	if !strings.Contains(lined, "--[[incomplete output with shared/self-references skipped]]") {
		t.Fatalf("Line cycle missing warning: %q", lined)
	}

	// Table used as key
	keyTbl := rt.NewTableFromSlice([]rt.Value{rt.IntValue(99)})
	outer := rt.NewTable()
	outer.Set(rt.TableValue(keyTbl), rt.StringValue("found"))
	keyDump := Dump(rt.TableValue(outer), DefaultDumpOptions())
	keyRes := evalSerpentDump(t, keyDump).AsTable()
	k, v, ok := keyRes.Next(rt.NilValue)
	if !ok || k.Type() != rt.TableType || k.AsTable().Get(rt.IntValue(1)).AsInt() != 99 || v.AsString() != "found" {
		t.Fatalf("table-key round-trip failed: k=%v v=%v dump=%q", k, v, keyDump)
	}
}

func TestSerpentOptionsMaxLevelAndNoCode(t *testing.T) {
	inner := rt.NewTableFromSlice([]rt.Value{rt.IntValue(1)})
	outer := rt.NewTable()
	outer.Set(rt.StringValue("nested"), rt.TableValue(inner))

	opts := DefaultLineOptions()
	opts.MaxLevel = 1
	opts.Comment = -1
	got := Line(rt.TableValue(outer), opts)
	if !strings.Contains(got, "nested = {} --[[maxlvl]]") {
		t.Fatalf("MaxLevel=1 output = %q, want maxlvl comment", got)
	}

	fn := rt.NewGoFunction(func(*rt.Thread, *rt.GoCont) (rt.Cont, error) { return nil, nil }, "f", 0, false)
	fnOpts := DefaultLineOptions()
	fnOpts.NoCode = true
	fnOpts.Comment = 0
	if gotFn := Line(rt.FunctionValue(fn), fnOpts); gotFn != "function() --[[..skipped..]] end" {
		t.Fatalf("NoCode function = %q", gotFn)
	}
}

func TestParseParams(t *testing.T) {
	opts, set := ParseParams(`STACK -- {maxlevel=2, nocode=true, sparse=false}`, DefaultDumpOptions())
	if !set["maxlevel"] || opts.MaxLevel != 2 {
		t.Fatalf("maxlevel = %d (set=%v), want 2", opts.MaxLevel, set["maxlevel"])
	}
	if !set["nocode"] || !opts.NoCode {
		t.Fatalf("nocode = %v (set=%v), want true", opts.NoCode, set["nocode"])
	}
	if !set["sparse"] || opts.Sparse {
		t.Fatalf("sparse = %v (set=%v), want false", opts.Sparse, set["sparse"])
	}

	eopts, eset := ParseParams(`EXEC return x -- {stack=3, comment=false, maxnum=5, numformat="%.6g"}`, DefaultLineOptions())
	if !eset["stack"] || eopts.StackLevel != 3 {
		t.Fatalf("stack = %d, want 3", eopts.StackLevel)
	}
	if !eset["comment"] || eopts.Comment != 0 {
		t.Fatalf("comment = %d, want 0", eopts.Comment)
	}
	if !eset["maxnum"] || eopts.MaxNum != 5 {
		t.Fatalf("maxnum = %d, want 5", eopts.MaxNum)
	}
	if !eset["numformat"] || eopts.NumFormat != "%.6g" {
		t.Fatalf("numformat = %q, want %%.6g", eopts.NumFormat)
	}

	// Trailing string containing "-- {...}" should NOT be parsed as params.
	_, none := ParseParams(`EXEC return "hello -- {maxlevel=1}"`, DefaultLineOptions())
	if len(none) != 0 {
		t.Fatalf("expected no params parsed from string literal, got %v", none)
	}
}

func TestSerpentHardening(t *testing.T) {
	// Finding #11: Malicious/invalid numformat falls back to "%.17g".
	for _, bad := range []string{"%s", "%100000f", "%d", "%999.999g", "foo%g"} {
		opts := DefaultLineOptions()
		opts.NumFormat = bad
		if got := Line(rt.FloatValue(1.5), opts); got != "1.5" {
			t.Fatalf("Line(1.5, numformat=%q) = %q, want 1.5", bad, got)
		}
		popts, _ := ParseParams(`EXEC return 1 -- {numformat="`+bad+`"}`, DefaultLineOptions())
		if popts.NumFormat != "%.17g" {
			t.Fatalf("ParseParams accepted invalid numformat %q -> %q", bad, popts.NumFormat)
		}
	}

	// Finding #19: MaxLevel enforced on nested table keys and values under table keys,
	// and emitted Lua remains valid and executable.
	deepKey := rt.NewTable()
	deepKeyInner := rt.NewTable()
	deepKeyInner.Set(rt.StringValue("leaf"), rt.IntValue(99))
	deepKey.Set(rt.StringValue("nested"), rt.TableValue(deepKeyInner))

	deepVal := rt.NewTable()
	deepValInner := rt.NewTable()
	deepValInner.Set(rt.StringValue("secret"), rt.IntValue(77))
	deepVal.Set(rt.StringValue("nested"), rt.TableValue(deepValInner))

	root := rt.NewTable()
	root.Set(rt.TableValue(deepKey), rt.TableValue(deepVal))

	lvlOpts := DefaultDumpOptions()
	lvlOpts.MaxLevel = 2
	lvlOpts.Comment = 0
	dumped := Dump(rt.TableValue(root), lvlOpts)
	if strings.Contains(dumped, "leaf") || strings.Contains(dumped, "secret") {
		t.Fatalf("MaxLevel=2 leaked nested table key/value contents: %s", dumped)
	}
	// Must still compile and execute cleanly as Lua!
	evalRes := evalSerpentDump(t, dumped)
	if evalRes.Type() != rt.TableType {
		t.Fatalf("evaluated MaxLevel=2 table-key dump returned %v, want table", evalRes)
	}

	// Finding #19: MaxNum with SortKeys=false caps key scan early.
	big := rt.NewTable()
	for i := 0; i < 500; i++ {
		big.Set(rt.StringValue("k"+string(rune('a'+(i%26)))+string(rune('0'+(i/26)))), rt.IntValue(int64(i)))
	}
	numOpts := DefaultLineOptions()
	numOpts.SortKeys = false
	numOpts.MaxNum = 3
	numOpts.Comment = 0
	gotBig := Line(rt.TableValue(big), numOpts)
	if strings.Count(gotBig, "=") != 3 {
		t.Fatalf("MaxNum=3 unsorted emitted %q (want exactly 3 entries)", gotBig)
	}

	// Low polish: extractTrailingParams handles escaped backslash before quote `\\"`.
	pOpts, pSet := ParseParams(`EXEC return 1 -- {maxlevel=2, numformat="%.4g", tag="a\\"}`, DefaultLineOptions())
	if !pSet["maxlevel"] || pOpts.MaxLevel != 2 || !pSet["numformat"] || pOpts.NumFormat != "%.4g" {
		t.Fatalf("ParseParams with escaped backslash failed: opts=%+v set=%v", pOpts, pSet)
	}

	// Low polish: Lua 5.5 "global" keyword is quoted as ["global"].
	gt := rt.NewTable()
	gt.Set(rt.StringValue("global"), rt.IntValue(1))
	gOpts := DefaultLineOptions()
	gOpts.Comment = 0
	if got := Line(rt.TableValue(gt), gOpts); got != `{["global"] = 1}` {
		t.Fatalf("Line({global=1}) = %q, want {[\"global\"] = 1}", got)
	}

	// Low polish: NoHuge=true emits valid Lua expressions (math.huge, -math.huge, 0/0).
	nhOpts := DefaultDumpOptions()
	nhOpts.NoHuge = true
	nhOpts.Comment = 0
	for _, tc := range []struct {
		name string
		val  rt.Value
		want string
	}{
		{"+inf", rt.FloatValue(math.Inf(1)), "math.huge"},
		{"-inf", rt.FloatValue(math.Inf(-1)), "-math.huge"},
		{"nan", rt.FloatValue(math.NaN()), "0/0"},
	} {
		out := Dump(tc.val, nhOpts)
		if !strings.Contains(out, tc.want) {
			t.Fatalf("NoHuge Dump(%s) = %q, want substring %q", tc.name, out, tc.want)
		}
		// Must compile cleanly (eval with math loaded).
		r := rt.New(nil)
		r.GlobalEnv().Set(rt.StringValue("math"), rt.TableValue(func() *rt.Table {
			m := rt.NewTable()
			m.Set(rt.StringValue("huge"), rt.FloatValue(math.Inf(1)))
			return m
		}()))
		clos, err := r.CompileAndLoadLuaChunk("nohuge", []byte(out), rt.TableValue(r.GlobalEnv()))
		if err != nil {
			t.Fatalf("NoHuge Dump(%s) failed to compile %q: %v", tc.name, out, err)
		}
		term := rt.NewTerminationWith(nil, 1, false)
		if err := rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, term); err != nil {
			t.Fatalf("NoHuge Dump(%s) failed to run %q: %v", tc.name, out, err)
		}
		res := term.Get(0)
		if tc.name == "nan" {
			if res.Type() != rt.FloatType || !math.IsNaN(res.AsFloat()) {
				t.Fatalf("NoHuge NaN eval = %v", res)
			}
		} else if res != tc.val {
			t.Fatalf("NoHuge %s eval = %v, want %v", tc.name, res, tc.val)
		}
	}
}

