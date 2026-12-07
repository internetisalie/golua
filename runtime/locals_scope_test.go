package runtime_test

import (
	"io"
	"testing"

	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
)

// With debug info, a local that is never used after its declaration stays
// visible to the Debugger in a caller frame (here across pcall) until the end
// of its scope, as in PUC Lua.
func TestUnusedLocalVisibleInCallerFrame(t *testing.T) {
	src := "local function f()\n  local inner = 1\n  return inner\nend\nlocal where = \"main\"\npcall(f)\n"
	r := rt.New(io.Discard, rt.WithDebugInfo())
	defer lib.LoadAll(r)()
	var found bool
	dbg := &testDebugger{onEvt: func(_ *rt.Thread, c rt.Cont, ev rt.DebugEvent, line int32) error {
		if ev != rt.DebugEventLine || line != 3 {
			return nil
		}
		for p := c; p != nil; p = p.Parent() {
			if lc, ok := rt.UnwrapCont(p).(*rt.LuaCont); ok && lc.DebugInfo().What == "main" {
				for _, s := range lc.ActiveLocals() {
					if s.Name == "where" && s.Value.AsString() == "main" {
						found = true
					}
				}
			}
		}
		return nil
	}}
	r.SetDebugger(dbg, rt.HookFlagLine)
	if _, err := runChunk(t, r, "@scope.lua", src); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("local 'where' not visible in the main frame while f runs")
	}
}
