package mobdebug_test

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/internetisalie/golua/debugger"
	"github.com/internetisalie/golua/debugger/mobdebug"
	rt "github.com/internetisalie/golua/runtime"
)

const runningLoopSrc = `local function inc(n)
  return n + 1
end
counter = 0
while true do
  counter = inc(counter)
end
`

// startRunningLoop attaches a VM running runningLoopSrc as @loop.lua to a
// listening server, connects a client, and returns it with the VM's result.
func startRunningLoop(t *testing.T, cfg debugger.Config) (*testClient, *debugger.Hub, <-chan error, func()) {
	t.Helper()
	return startScript(t, cfg, "@loop.lua", runningLoopSrc)
}

// startScript connects a client to a listening server, then runs src as
// chunk name on an attached VM (which pauses silently at entry).
func startScript(t *testing.T, cfg debugger.Config, name, src string) (*testClient, *debugger.Hub, <-chan error, func()) {
	t.Helper()
	r, cleanup := newTestRuntime()
	hub := debugger.NewHub(cfg)
	hub.Attach("main", r)
	srv := mobdebug.NewServer(hub)
	if err := srv.Listen("127.0.0.1:0"); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	conn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c := newTestClient(t, conn)
	if err := srv.WaitForClient(t.Context()); err != nil {
		t.Fatalf("WaitForClient: %v", err)
	}
	clos, err := r.CompileAndLoadLuaChunk(name, []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
	}()
	return c, hub, vmDone, func() {
		c.close()
		_ = srv.Close()
		cleanup()
	}
}

func expectPausedLoop(t *testing.T, c *testClient) string {
	t.Helper()
	line := c.readLine()
	if !strings.HasPrefix(line, "202 Paused loop.lua ") {
		t.Fatalf("got %q, want 202 Paused loop.lua <line>", line)
	}
	return line
}

func exitLoop(t *testing.T, c *testClient, vmDone <-chan error) {
	t.Helper()
	c.send("EXIT")
	c.expectOK()
	select {
	case err := <-vmDone:
		if !errors.Is(err, debugger.ErrDebugExit) {
			t.Fatalf("VM err = %v, want ErrDebugExit", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("VM did not exit")
	}
}

// SETB/DELB sent while the target runs are applied without a reply (stock
// MobDebug's handle_breakpoint; controllers send them as asetb/adelb).
func TestServerSetbDelbWhileRunningSendNoReply(t *testing.T) {
	c, _, vmDone, done := startRunningLoop(t, debugger.Config{})
	defer done()

	c.send("RUN")
	c.expectOK()
	time.Sleep(10 * time.Millisecond)

	c.send("SETB loop.lua 6")
	// The very next line must be the breakpoint hit, not a stray 200 OK.
	if got := c.readLine(); got != "202 Paused loop.lua 6" {
		t.Fatalf("after SETB while running got %q, want 202 Paused loop.lua 6", got)
	}
	// While paused, SETB/DELB reply as usual.
	c.send("DELB loop.lua 6")
	c.expectOK()

	c.send("RUN")
	c.expectOK()
	time.Sleep(10 * time.Millisecond)
	c.send("DELB loop.lua 6")
	c.send("SETB loop.lua 2")
	if got := c.readLine(); got != "202 Paused loop.lua 2" {
		t.Fatalf("after DELB+SETB while running got %q, want 202 Paused loop.lua 2", got)
	}
	exitLoop(t, c, vmDone)
}

// OVER sent while running behaves like stock MobDebug: the debuggee stops at
// the current line (202), answers 200 OK, then steps over from there (202).
func TestServerOverWhileRunningStops(t *testing.T) {
	c, _, vmDone, done := startRunningLoop(t, debugger.Config{})
	defer done()

	c.send("RUN")
	c.expectOK()
	time.Sleep(10 * time.Millisecond)

	c.send("OVER")
	expectPausedLoop(t, c)
	c.expectOK()
	expectPausedLoop(t, c)

	// STACK while running also stops first, then answers with a real stack.
	c.send("RUN")
	c.expectOK()
	time.Sleep(10 * time.Millisecond)
	c.send("STACK")
	expectPausedLoop(t, c)
	if got := c.readLine(); !strings.HasPrefix(got, "200 OK ") || !strings.Contains(got, `"loop.lua"`) {
		t.Fatalf("STACK while running = %q, want non-empty stack", got)
	}
	exitLoop(t, c, vmDone)
}
