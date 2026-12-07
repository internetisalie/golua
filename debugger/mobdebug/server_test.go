package mobdebug_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/internetisalie/golua/debugger"
	"github.com/internetisalie/golua/debugger/mobdebug"
	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
)

type testClient struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
}

func newTestClient(t *testing.T, conn net.Conn) *testClient {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	return &testClient{t: t, conn: conn, r: bufio.NewReader(conn)}
}

func (c *testClient) close() {
	_ = c.conn.Close()
}

func (c *testClient) send(cmd string) {
	c.t.Helper()
	if !strings.HasSuffix(cmd, "\n") {
		cmd += "\n"
	}
	if _, err := io.WriteString(c.conn, cmd); err != nil {
		c.t.Fatalf("send %q: %v", cmd, err)
	}
}

func (c *testClient) readLine() string {
	c.t.Helper()
	line, err := c.r.ReadString('\n')
	if err != nil {
		c.t.Fatalf("readLine: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

func (c *testClient) readBytes(n int) string {
	c.t.Helper()
	buf := make([]byte, n)
	if _, err := io.ReadFull(c.r, buf); err != nil {
		c.t.Fatalf("readBytes(%d): %v", n, err)
	}
	return string(buf)
}

func (c *testClient) expectOK() {
	c.t.Helper()
	if got := c.readLine(); got != "200 OK" {
		c.t.Fatalf("got %q, want %q", got, "200 OK")
	}
}

func (c *testClient) readLengthPrefixed(wantPrefix string) string {
	c.t.Helper()
	header := c.readLine()
	if !strings.HasPrefix(header, wantPrefix) {
		c.t.Fatalf("header = %q, want prefix %q", header, wantPrefix)
	}
	lenStr := strings.TrimSpace(strings.TrimPrefix(header, wantPrefix))
	n, err := strconv.Atoi(lenStr)
	if err != nil {
		c.t.Fatalf("invalid length in %q: %v", header, err)
	}
	return c.readBytes(n)
}

func parseSerpentLua(t *testing.T, code string) rt.Value {
	t.Helper()
	r := rt.New(nil)
	clos, err := r.CompileAndLoadLuaChunk("parse_serpent", []byte(code), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile serpent %q: %v", code, err)
	}
	term := rt.NewTerminationWith(nil, 1, false)
	if err := rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, term); err != nil {
		t.Fatalf("run serpent %q: %v", code, err)
	}
	return term.Get(0)
}

func newTestRuntime() (*rt.Runtime, func()) {
	r := rt.New(nil, rt.WithDebugInfo())
	cleanup := lib.LoadAll(r)
	return r, cleanup
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestServerConnectFullSession(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	r, cleanup := newTestRuntime()
	defer cleanup()
	origOut := &syncBuffer{}
	r.Stdout = origOut

	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	srv := mobdebug.NewServer(hub)
	srv.WrapStdout(r)
	defer srv.Close()

	// Accept controller connection concurrently.
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Connect(ctx, ln.Addr().String()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	client := newTestClient(t, <-accepted)
	defer client.close()

	src := `local up = 5
watched = 0
local function helper()
  up = up + 1
  return up
end
local function run()
  local r = helper()
  watched = 1
  watched = 2
  print("copied_msg")
  print("redirected_msg")
  return r
end
result = run()
`
	clos, err := r.CompileAndLoadLuaChunk("@/project/src/main.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	vmDone := make(chan error, 1)
	go func() {
		vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
	}()

	// BASEDIR before RUN
	client.send("BASEDIR /project/src")
	client.expectOK()

	// LOAD 0 - returns 201 Started <relfile> <line>
	client.send("LOAD 0 -")
	if got := client.readLine(); got != "201 Started main.lua 1" {
		t.Fatalf("LOAD reply = %q, want %q", got, "201 Started main.lua 1")
	}

	// STACK before RUN (Lunar DEBUG-05 Probe E: real frame with BASEDIR-relative field 2)
	client.send("STACK")
	stackLine := client.readLine()
	if !strings.HasPrefix(stackLine, "200 OK ") {
		t.Fatalf("STACK reply = %q", stackLine)
	}
	stackTbl := parseSerpentLua(t, strings.TrimPrefix(stackLine, "200 OK ")).AsTable()
	if stackTbl.Len() < 1 {
		t.Fatalf("expected >= 1 stack frame before RUN, got %d", stackTbl.Len())
	}
	topFrame := stackTbl.Get(rt.IntValue(1)).AsTable()
	topInfo := topFrame.Get(rt.IntValue(1)).AsTable()
	if !topInfo.Get(rt.IntValue(1)).IsNil() {
		t.Errorf("main frame name = %v, want nil", topInfo.Get(rt.IntValue(1)))
	}
	if got := topInfo.Get(rt.IntValue(2)).AsString(); got != "main.lua" {
		t.Errorf("frame field 2 = %q, want %q", got, "main.lua")
	}
	if got := topInfo.Get(rt.IntValue(4)).AsInt(); got != 1 {
		t.Errorf("frame currentline = %d, want 1", got)
	}

	// Set breakpoint inside helper() line 4 and RUN
	client.send("SETB main.lua 4")
	client.expectOK()
	client.send("RUN")
	client.expectOK()
	if got := client.readLine(); got != "202 Paused main.lua 4" {
		t.Fatalf("pause = %q, want %q", got, "202 Paused main.lua 4")
	}

	// STACK inside helper() has >= 3 frames (helper -> run -> main) and upvalue `up`
	client.send("STACK -- {maxlevel=1}")
	stackLine = client.readLine()
	stackTbl = parseSerpentLua(t, strings.TrimPrefix(stackLine, "200 OK ")).AsTable()
	if stackTbl.Len() < 3 {
		t.Fatalf("expected >= 3 frames in helper(), got %d", stackTbl.Len())
	}
	helperUps := stackTbl.Get(rt.IntValue(1)).AsTable().Get(rt.IntValue(3)).AsTable()
	upPair := helperUps.Get(rt.StringValue("up")).AsTable()
	if upPair == nil || upPair.Get(rt.IntValue(1)).AsInt() != 5 {
		t.Fatalf("expected upvalue up=5 in STACK, got %v", upPair)
	}

	// EXEC reading upvalue, multiline with \r\x0c, caller frame -- {stack=2}, and mutating upvalue
	client.send("EXEC return up + 10")
	payload := client.readLengthPrefixed("200 OK ")
	arr := parseSerpentLua(t, payload).AsTable()
	if got := arr.Get(rt.IntValue(1)).AsString(); got != "15" {
		t.Fatalf("EXEC return up+10 = %q, want \"15\"", got)
	}

	client.send("EXEC return type(helper) -- {stack=2}")
	payload = client.readLengthPrefixed("200 OK ")
	arr = parseSerpentLua(t, payload).AsTable()
	if got := arr.Get(rt.IntValue(1)).AsString(); got != `"function"` {
		t.Fatalf("EXEC -- {stack=2} = %q, want \"function\"", got)
	}

	client.send("EXEC local a = 2\r\x0creturn a * 3")
	payload = client.readLengthPrefixed("200 OK ")
	arr = parseSerpentLua(t, payload).AsTable()
	if got := arr.Get(rt.IntValue(1)).AsString(); got != "6" {
		t.Fatalf("multiline EXEC = %q, want \"6\"", got)
	}

	// EXEC syntax error -> 401 Error in Expression
	client.send("EXEC return (")
	errMsg := client.readLengthPrefixed("401 Error in Expression ")
	if errMsg == "" {
		t.Fatal("expected non-empty error message for bad EXEC")
	}

	// EXEC mutate upvalue so helper() returns 101
	client.send("EXEC up = 100")
	_ = client.readLengthPrefixed("200 OK ")

	// OUT from helper() returns into run() (line 9)
	client.send("OUT")
	client.expectOK()
	if got := client.readLine(); got != "202 Paused main.lua 9" {
		t.Fatalf("after OUT: %q, want %q", got, "202 Paused main.lua 9")
	}

	// Watch on watched == 2
	client.send("SETW watched == 2")
	if got := client.readLine(); got != "200 OK 1" {
		t.Fatalf("SETW reply = %q, want %q", got, "200 OK 1")
	}
	client.send("RUN")
	client.expectOK()
	if got := client.readLine(); got != "203 Paused main.lua 11 1" {
		t.Fatalf("watch pause = %q, want %q", got, "203 Paused main.lua 11 1")
	}
	client.send("DELW 1")
	client.expectOK()
	client.send("DELW 99")
	if got := client.readLine(); got != "400 Bad Request" {
		t.Fatalf("DELW 99 reply = %q, want 400 Bad Request", got)
	}

	// OUTPUT stdout c (copy) -> step over line 11 print("copied_msg")
	client.send("OUTPUT stdout c")
	client.expectOK()
	client.send("OVER")
	client.expectOK()
	out1 := client.readLengthPrefixed("204 Output stdout ")
	if out1 != "copied_msg\n" {
		t.Fatalf("204 Output copy = %q, want %q", out1, "copied_msg\n")
	}
	if got := client.readLine(); got != "202 Paused main.lua 12" {
		t.Fatalf("after OVER line 11 = %q", got)
	}
	if !strings.Contains(origOut.String(), "copied_msg\n") {
		t.Fatalf("orig stdout missing copied_msg: %q", origOut.String())
	}

	// OUTPUT stdout r (redirect) -> step over line 12 print("redirected_msg")
	client.send("OUTPUT stdout r")
	client.expectOK()
	client.send("OVER")
	client.expectOK()
	out2 := client.readLengthPrefixed("204 Output stdout ")
	if out2 != "redirected_msg\n" {
		t.Fatalf("204 Output redirect = %q, want %q", out2, "redirected_msg\n")
	}
	if got := client.readLine(); got != "202 Paused main.lua 13" {
		t.Fatalf("after OVER line 12 = %q", got)
	}
	if strings.Contains(origOut.String(), "redirected_msg") {
		t.Fatalf("orig stdout should NOT contain redirected_msg: %q", origOut.String())
	}

	// DONE detaches and lets script finish
	client.send("DONE")
	select {
	case err := <-vmDone:
		if err != nil {
			t.Fatalf("VM returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("VM timed out after DONE")
	}
	if got := r.GlobalEnv().Get(rt.StringValue("result")).AsInt(); got != 101 {
		t.Fatalf("result = %d, want 101 (from mutated upvalue)", got)
	}
}

func TestServerBoundedEvalRunaway(t *testing.T) {
	if !rt.QuotasAvailable {
		t.Skip("quotas disabled in noquotas build")
	}
	r, cleanup := newTestRuntime()
	defer cleanup()

	hub := debugger.NewHub(debugger.Config{
		EvalLimits: rt.RuntimeResources{Cpu: 5000},
	})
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
	// Start the VMs only once the session has begun, so they stop at their
	// entry pause instead of running to the end before the client is in.
	if err := srv.WaitForClient(t.Context()); err != nil {
		t.Fatalf("WaitForClient: %v", err)
	}

	clos, err := r.CompileAndLoadLuaChunk("@main.lua", []byte("x = 1\ny = 2\n"), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
	}()

	// Runaway EXEC must fail cleanly with 401 Error in Expression.
	client.send("EXEC while true do end")
	errMsg := client.readLengthPrefixed("401 Error in Expression ")
	if errMsg == "" {
		t.Fatal("expected quota error message from runaway EXEC")
	}

	// Subsequent normal EXEC still works and paused VM is untouched.
	client.send("EXEC return 2 + 2")
	payload := client.readLengthPrefixed("200 OK ")
	arr := parseSerpentLua(t, payload).AsTable()
	if got := arr.Get(rt.IntValue(1)).AsString(); got != "4" {
		t.Fatalf("EXEC after runaway = %q, want \"4\"", got)
	}

	client.send("DONE")
	if err := <-vmDone; err != nil {
		t.Fatalf("VM returned error: %v", err)
	}
}

func TestServerListenMidRunAttachSuspendReconnectAndExit(t *testing.T) {
	r, cleanup := newTestRuntime()
	defer cleanup()

	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	srv := mobdebug.NewServer(hub)
	defer srv.Close()

	if err := srv.Listen("127.0.0.1:0"); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	src := `counter = 0
while true do
  counter = counter + 1
end
`
	clos, err := r.CompileAndLoadLuaChunk("@loop.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
	}()

	// Let the loop run freely with zero debugger overhead before attaching.
	time.Sleep(15 * time.Millisecond)

	// Client 1 attaches mid-run: must arm StepInto so STACK before RUN returns a real frame!
	conn1, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	c1 := newTestClient(t, conn1)

	c1.send("STACK")
	stackLine := c1.readLine()
	if !strings.HasPrefix(stackLine, "200 OK ") {
		t.Fatalf("mid-run STACK = %q", stackLine)
	}
	stackTbl := parseSerpentLua(t, strings.TrimPrefix(stackLine, "200 OK ")).AsTable()
	if stackTbl.Len() < 1 {
		t.Fatal("mid-run STACK before RUN returned empty stack")
	}
	if got := stackTbl.Get(rt.IntValue(1)).AsTable().Get(rt.IntValue(1)).AsTable().Get(rt.IntValue(2)).AsString(); got != "loop.lua" {
		t.Fatalf("mid-run STACK file = %q, want loop.lua", got)
	}

	// RUN then SUSPEND breaks the loop asynchronously with 202 Paused (no 200 OK for SUSPEND).
	c1.send("RUN")
	c1.expectOK()
	time.Sleep(10 * time.Millisecond)
	c1.send("SUSPEND")
	pauseLine := c1.readLine()
	if !strings.HasPrefix(pauseLine, "202 Paused loop.lua ") {
		t.Fatalf("after SUSPEND = %q, want 202 Paused loop.lua ...", pauseLine)
	}

	// DONE disconnects client 1 and resumes loop.
	c1.send("DONE")
	// Wait for server to close conn1 so active session is cleared.
	_, _ = io.Copy(io.Discard, c1.r)
	c1.close()

	// Client 2 reconnects to the SAME listener and issues EXIT.
	conn2, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	c2 := newTestClient(t, conn2)
	defer c2.close()

	c2.send("EXIT")
	c2.expectOK()

	select {
	case err := <-vmDone:
		if !errors.Is(err, debugger.ErrDebugExit) {
			t.Fatalf("VM err = %v, want ErrDebugExit", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("VM timed out after EXIT")
	}
}

func TestServerMultiVMHelloThreadsThread(t *testing.T) {
	rA, cleanupA := newTestRuntime()
	defer cleanupA()
	rB, cleanupB := newTestRuntime()
	defer cleanupB()

	hub := debugger.NewHub(debugger.Config{PauseMode: debugger.PauseAll})
	hub.Attach("botA", rA, debugger.WithSourcePrefix("botA"))
	hub.Attach("botB", rB, debugger.WithSourcePrefix("botB"))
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
	// Start the VMs only once the session has begun, so they stop at their
	// entry pause instead of running to the end before the client is in.
	if err := srv.WaitForClient(t.Context()); err != nil {
		t.Fatalf("WaitForClient: %v", err)
	}

	rA.GlobalEnv().Set(rt.StringValue("who"), rt.StringValue("botA"))
	rB.GlobalEnv().Set(rt.StringValue("who"), rt.StringValue("botB"))
	srcA := "for i = 1, 5 do\n  x = i\n  z = x\nend\n"
	srcB := "y = 0\nwhile not stop_b do\n  y = y + 1\nend\n"
	closA, err := rA.CompileAndLoadLuaChunk("@main.lua", []byte(srcA), rt.TableValue(rA.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile A: %v", err)
	}
	closB, err := rB.CompileAndLoadLuaChunk("@main.lua", []byte(srcB), rt.TableValue(rB.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile B: %v", err)
	}

	doneA := make(chan error, 1)
	doneB := make(chan error, 1)
	go func() {
		doneA <- rt.Call(rA.MainThread(), rt.FunctionValue(closA), nil, rt.NewTerminationWith(nil, 0, false))
	}()
	go func() {
		doneB <- rt.Call(rB.MainThread(), rt.FunctionValue(closB), nil, rt.NewTerminationWith(nil, 0, false))
	}()

	// Probe HELLO
	client.send("HELLO")
	helloLine := client.readLine()
	if !strings.HasPrefix(helloLine, "200 OK ") {
		t.Fatalf("HELLO reply = %q", helloLine)
	}
	helloTbl := parseSerpentLua(t, strings.TrimPrefix(helloLine, "200 OK ")).AsTable()
	if got := helloTbl.Get(rt.StringValue("protocol")).AsString(); got != "mobdebug" {
		t.Errorf("protocol = %q", got)
	}
	if got := helloTbl.Get(rt.StringValue("version")).AsString(); got != "0.805" {
		t.Errorf("version = %q", got)
	}
	if got := helloTbl.Get(rt.StringValue("server")).AsString(); got != "golua" {
		t.Errorf("server = %q", got)
	}
	if got := helloTbl.Get(rt.StringValue("lua")).AsString(); got != "5.5" {
		t.Errorf("lua = %q", got)
	}
	caps := helloTbl.Get(rt.StringValue("capabilities")).AsTable()
	if !caps.Get(rt.StringValue("threads")).AsBool() {
		t.Errorf("capabilities.threads = false, want true")
	}
	if !caps.Get(rt.StringValue("locals")).AsBool() {
		t.Errorf("capabilities.locals = false, want true")
	}

	// Break on botA/main.lua line 3 under PauseAll
	client.send("SETB botA/main.lua 3")
	client.expectOK()
	client.send("RUN")
	client.expectOK()
	if got := client.readLine(); got != "202 Paused botA/main.lua 3" {
		t.Fatalf("pause = %q, want 202 Paused botA/main.lua 3", got)
	}

	// Wait briefly so botB also hits its PauseAll secondary pause.
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer waitCancel()
	if _, err := hub.WaitPaused(waitCtx, 2); err != nil {
		t.Fatalf("botB did not pause under PauseAll: %v", err)
	}

	// THREADS reports both targets paused.
	client.send("THREADS")
	threadsLine := client.readLine()
	if !strings.HasPrefix(threadsLine, "200 OK ") {
		t.Fatalf("THREADS reply = %q", threadsLine)
	}
	threadsArr := parseSerpentLua(t, strings.TrimPrefix(threadsLine, "200 OK ")).AsTable()
	if threadsArr.Len() != 2 {
		t.Fatalf("THREADS len = %d, want 2", threadsArr.Len())
	}
	t1 := threadsArr.Get(rt.IntValue(1)).AsTable()
	t2 := threadsArr.Get(rt.IntValue(2)).AsTable()
	if t1.Get(rt.StringValue("name")).AsString() != "botA" || !t1.Get(rt.StringValue("active")).AsBool() {
		t.Errorf("thread 1 unexpected: name=%v active=%v", t1.Get(rt.StringValue("name")), t1.Get(rt.StringValue("active")))
	}
	if t2.Get(rt.StringValue("name")).AsString() != "botB" || t2.Get(rt.StringValue("status")).AsString() != "paused" {
		t.Errorf("thread 2 unexpected: name=%v status=%v", t2.Get(rt.StringValue("name")), t2.Get(rt.StringValue("status")))
	}

	// Switch to botB by numeric ID, inspect and mutate its state so it exits after DONE.
	client.send("THREAD 2")
	client.expectOK()
	client.send("EXEC return who")
	payload := client.readLengthPrefixed("200 OK ")
	arr := parseSerpentLua(t, payload).AsTable()
	if got := arr.Get(rt.IntValue(1)).AsString(); got != `"botB"` {
		t.Fatalf("EXEC on thread 2 = %q, want \"botB\"", got)
	}
	client.send("EXEC stop_b = true")
	_ = client.readLengthPrefixed("200 OK ")

	// Switch back to botA by name.
	client.send("THREAD botA")
	client.expectOK()
	client.send("EXEC return who")
	payload = client.readLengthPrefixed("200 OK ")
	arr = parseSerpentLua(t, payload).AsTable()
	if got := arr.Get(rt.IntValue(1)).AsString(); got != `"botA"` {
		t.Fatalf("EXEC on thread botA = %q, want \"botA\"", got)
	}

	// Unknown thread returns 400 Bad Request.
	client.send("THREAD missing")
	if got := client.readLine(); got != "400 Bad Request" {
		t.Fatalf("THREAD missing = %q, want 400 Bad Request", got)
	}

	client.send("DONE")
	if err := <-doneA; err != nil {
		t.Fatalf("botA err: %v", err)
	}
	if err := <-doneB; err != nil {
		t.Fatalf("botB err: %v", err)
	}
}

func TestServerUnhandledErrorAndBadCommands(t *testing.T) {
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

	// Unknown and malformed commands return 400 Bad Request and keep session alive.
	for _, bad := range []string{"UNKNOWN", "SETB onlyfile", "DELB", "OUTPUT stderr c", "THREAD"} {
		client.send(bad)
		if got := client.readLine(); got != "400 Bad Request" {
			t.Fatalf("cmd %q -> %q, want 400 Bad Request", bad, got)
		}
	}
	client.send("SETW return (")
	if msg := client.readLengthPrefixed("401 Error in Expression "); msg == "" {
		t.Fatal("expected error body for bad SETW")
	}

	src := "local a = 1\n" +
		"pcall(function() table.sort({3, 2, 1}, function() error('sortcmp') end) end)\n" +
		"coroutine.resume(coroutine.create(function() error('incoro') end))\n" +
		"error('kaboom!')\n"
	clos, err := r.CompileAndLoadLuaChunk("@boom.lua", []byte(src), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		err := rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
		// Report the uncaught error and immediately close the server (mimicking the CLI).
		hub.ReportUncaughtError(0, err)
		_ = srv.Close()
		vmDone <- err
	}()

	client.send("RUN")
	client.expectOK()
	// Caught errors (pcall across table.sort, coroutine.resume) must not
	// produce a 401: the first and only 401 is the one that ends the program,
	// carrying the plain Lua error message.
	errBody := client.readLengthPrefixed("401 Error in Execution ")
	if errBody != "boom.lua:4: kaboom!" {
		t.Fatalf("401 Error in Execution body = %q, want %q", errBody, "boom.lua:4: kaboom!")
	}

	if err := <-vmDone; err == nil {
		t.Fatal("expected Lua runtime error")
	} else if !strings.Contains(fmt.Sprint(err), "kaboom!") {
		t.Fatalf("unexpected VM err: %v", err)
	}
}
