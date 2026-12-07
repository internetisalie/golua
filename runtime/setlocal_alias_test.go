package runtime_test

import (
	"io"
	"testing"

	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
)

// setlocalAliasSrc holds the two cases where an optimised local shares its
// register with another variable: a dead copy (y = x) that copy propagation
// reads through its source, and a numeric for loop variable.  debug.setlocal
// on the local must not change the other variable.
const setlocalAliasSrc = `
local function setlocalNamed(name, v)
	local i = 1
	while true do
		local n = debug.getlocal(2, i)
		if n == nil then return nil end
		if n == name then
			local set = debug.setlocal(2, i, v) -- not a tail call: level 2 must stay
			return set
		end
		i = i + 1
	end
end

local ySet
local function h(x)
	local y = x
	ySet = setlocalNamed("y", 1000)
	return x, y
end

local function loop()
	local count = 0
	for i = 1, 3 do
		setlocalNamed("i", 10)
		count = count + 1
	end
	return count
end

local hx, hy = h(5)
return string.format("%d %d %d %s", hx, hy, loop(), tostring(ySet))
`

func TestSetLocalDoesNotWriteAliasedVariable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		debugInfo bool
		src       string
		want      string
	}{
		// Without debug info there are no locals to set.
		{"release", false, setlocalAliasSrc, "5 5 3 nil"},
		// With debug info, locals have their own registers.
		{"debugInfo", true, setlocalAliasSrc, "5 1000 3 y"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opts []rt.RuntimeOption
			if tc.debugInfo {
				opts = append(opts, rt.WithDebugInfo())
			}
			r := rt.New(io.Discard, opts...)
			defer lib.LoadAll(r)()
			val, err := runChunk(t, r, "@alias.lua", tc.src)
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := val.TryString(); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestSetLocalReadOnlyAfterCopyPropagation compiles with local metadata and
// copy propagation: y then shares x's register.  debug.setlocal finds y but
// must not write it, and x keeps its value.
func TestSetLocalReadOnlyAfterCopyPropagation(t *testing.T) {
	r := rt.New(io.Discard)
	defer lib.LoadAll(r)()
	clos, err := rt.CompileWithLocalsAndCopyPropagation(r, "@alias.lua", setlocalAliasSrc)
	if err != nil {
		t.Fatal(err)
	}
	val, err := rt.Call1(r.MainThread(), rt.FunctionValue(clos))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := val.AsString(), "5 5 3 nil"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
