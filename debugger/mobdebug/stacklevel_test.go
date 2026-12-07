package mobdebug_test

import (
	"strings"
	"testing"

	"github.com/internetisalie/golua/debugger"
	rt "github.com/internetisalie/golua/runtime"
)

// EXEC "-- {stack=N}" must evaluate in the frame STACK lists as [N], Go
// frames included, and reject levels past the bottom of the stack.
func TestServerExecStackLevelMatchesStack(t *testing.T) {
	src := `local function f()
  local where = "f"
  return where
end
local where = "main"
pcall(f)
return where
`
	c, _, vmDone, done := startScript(t, debugger.Config{}, "@lv.lua", src)
	defer done()

	c.send("SETB lv.lua 3")
	c.expectOK()
	c.send("RUN")
	c.expectOK()
	if got := c.readLine(); got != "202 Paused lv.lua 3" {
		t.Fatalf("got %q, want 202 Paused lv.lua 3", got)
	}

	c.send("STACK")
	stackLine := c.readLine()
	stack := parseSerpentLua(t, strings.TrimPrefix(stackLine, "200 OK ")).AsTable()
	if n := stack.Len(); n != 3 {
		t.Fatalf("STACK has %d frames, want 3 (f, pcall, main): %s", n, stackLine)
	}

	// A Go frame (pcall) reports currentline -1, like a C frame in PUC Lua.
	pcallInfo := stack.Get(rt.IntValue(2)).AsTable().Get(rt.IntValue(1)).AsTable()
	if cur := pcallInfo.Get(rt.IntValue(4)); cur != rt.IntValue(-1) {
		t.Fatalf("pcall frame currentline = %v, want -1", cur)
	}
	// maxlevel=0 is a real limit (0+4 levels), the same as STACK maxlevel=4
	// without the adjustment would be, not "unlimited".
	c.send("STACK -- {maxlevel=0}")
	zero := c.readLine()
	c.send("STACK -- {maxlevel=1}")
	one := c.readLine()
	if zero == stackLine || zero == one || !strings.Contains(zero, "--[[..skipped..]]") {
		t.Fatalf("STACK maxlevel=0 not limited to 4 levels:\n%s", zero)
	}

	exec := func(level string) string {
		t.Helper()
		c.send("EXEC return where -- {stack=" + level + "}")
		return c.readLengthPrefixed("200 OK ")
	}
	if got := exec("1"); !strings.Contains(got, `\"f\"`) {
		t.Fatalf("stack=1 -> %q, want f", got)
	}
	// Level 2 is pcall (a Go frame): no locals, so the global lookup gives nil.
	if got := exec("2"); !strings.Contains(got, `"nil"`) {
		t.Fatalf("stack=2 -> %q, want nil (pcall frame)", got)
	}
	if got := exec("3"); !strings.Contains(got, `\"main\"`) {
		t.Fatalf("stack=3 -> %q, want main", got)
	}
	c.send("EXEC return where -- {stack=4}")
	if msg := c.readLengthPrefixed("401 Error in Expression "); !strings.Contains(msg, "invalid stack level") {
		t.Fatalf("stack=4 error = %q", msg)
	}
	exitLoop(t, c, vmDone)
}
