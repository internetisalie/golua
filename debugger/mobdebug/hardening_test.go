package mobdebug_test

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/internetisalie/golua/debugger"
	"github.com/internetisalie/golua/debugger/mobdebug"
	rt "github.com/internetisalie/golua/runtime"
)

// Finding #11: Oversized wire command line (> 4 MiB) is rejected with 400 Bad Request
// and closes the session without unbounded memory allocation.
func TestHardeningOversizedCommandLineRejected(t *testing.T) {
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

	// Send a > 4 MiB line (4 MiB + 64 bytes).
	huge := "EXEC " + strings.Repeat("a", (4<<20)+64) + "\n"
	_, _ = io.WriteString(conn, huge)

	got := client.readLine()
	if got != "400 Bad Request" {
		t.Fatalf("oversized line reply = %q, want 400 Bad Request", got)
	}
	// Connection should be closed by server after rejecting oversized line.
	_, err = client.r.ReadString('\n')
	if err == nil {
		t.Fatal("expected EOF after oversized line rejection")
	}
}

// Finding #18: SETB and DELB reject line numbers that overflow int32 instead of
// wrapping around modulo 2^32.
func TestHardeningSetbDelbInt32OverflowRejected(t *testing.T) {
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

	// 4294967297 == (1 << 32) + 1; would wrap to line 1 under int32(atoi).
	client.send("SETB app.lua 4294967297")
	if got := client.readLine(); got != "400 Bad Request" {
		t.Fatalf("SETB int32 overflow = %q, want 400 Bad Request", got)
	}
	client.send("DELB app.lua 4294967297")
	if got := client.readLine(); got != "400 Bad Request" {
		t.Fatalf("DELB int32 overflow = %q, want 400 Bad Request", got)
	}
	client.send("DONE")
}

// Finding #16: Session teardown clears buffered pending output so partial lines
// do not bleed into the next session, and WrapStdout cleanup restores r.Stdout
// and unregisters the writer.
func TestHardeningOutputPendingResetAndWrapCleanup(t *testing.T) {
	r, cleanup := newTestRuntime()
	defer cleanup()
	origOut := &syncBuffer{}
	r.Stdout = origOut

	hub := debugger.NewHub(debugger.Config{})
	hub.Attach("main", r)
	srv := mobdebug.NewServer(hub)
	defer srv.Close()

	unwrap := srv.WrapStdout(r)
	if r.Stdout == origOut {
		t.Fatal("WrapStdout did not replace r.Stdout")
	}

	if err := srv.Listen("127.0.0.1:0"); err != nil {
		t.Fatalf("Listen: %v", err)
	}

	// Session 1: enable redirect, write partial line (no '\n'), then disconnect.
	conn1, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial 1: %v", err)
	}
	c1 := newTestClient(t, conn1)
	c1.send("OUTPUT stdout r")
	c1.expectOK()
	_, _ = io.WriteString(r.Stdout, "stale_partial_from_session_1")
	c1.send("DONE")
	_, _ = io.Copy(io.Discard, c1.r)
	c1.close()

	// Reconnect session 2 now that session 1 has torn down and reset pending buffers.
	conn2, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial 2: %v", err)
	}
	c2 := newTestClient(t, conn2)
	defer c2.close()

	c2.send("OUTPUT stdout r")
	c2.expectOK()
	_, _ = io.WriteString(r.Stdout, "fresh_line\n")

	chunk := c2.readLengthPrefixed("204 Output stdout ")
	if chunk != "fresh_line\n" {
		t.Fatalf("session 2 received %q, want %q (session 1 pending leaked!)", chunk, "fresh_line\n")
	}

	// Cleanup function restores r.Stdout and unregisters interceptor.
	unwrap()
	if r.Stdout != origOut {
		t.Fatal("WrapStdout cleanup did not restore original r.Stdout")
	}
	_, _ = io.WriteString(r.Stdout, "after_unwrap\n")
	if !strings.Contains(origOut.String(), "after_unwrap\n") {
		t.Fatalf("origOut missing post-unwrap write: %q", origOut.String())
	}
	c2.send("DONE")
}

// Finding #11: Malicious numformat passed over wire EXEC -- {numformat=...}
// is sanitized/rejected and falls back safely.
func TestHardeningWireMaliciousNumFormatRejected(t *testing.T) {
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

	clos, err := r.CompileAndLoadLuaChunk("@nf.lua", []byte(`local x = 1.5; return x`), rt.TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	vmDone := make(chan error, 1)
	go func() {
		vmDone <- rt.Call(r.MainThread(), rt.FunctionValue(clos), nil, rt.NewTerminationWith(nil, 0, false))
	}()

	client.send(`EXEC return 1.5 -- {numformat="%999999999f"}`)
	body := client.readLengthPrefixed("200 OK ")
	if len(body) > 128 || !strings.Contains(body, "1.5") {
		t.Fatalf("malicious numformat produced unexpected body (len=%d): %q", len(body), body[:min(len(body), 80)])
	}
	client.send("DONE")
	if err := <-vmDone; err != nil {
		t.Fatalf("VM err: %v", err)
	}
}
