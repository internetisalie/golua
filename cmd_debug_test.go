package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	rt "github.com/internetisalie/golua/runtime"
)

var (
	buildBinOnce sync.Once
	builtBinDir  string
	builtBinPath string
	buildBinErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if builtBinDir != "" {
		_ = os.RemoveAll(builtBinDir)
	}
	os.Exit(code)
}

func goluaBinary(t *testing.T) string {
	t.Helper()
	buildBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "golua-cli-debug-test-*")
		if err != nil {
			buildBinErr = err
			return
		}
		builtBinDir = dir
		bin := filepath.Join(dir, "golua")
		if goruntime.GOOS == "windows" {
			// exec cannot start a program without its extension.
			bin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", bin, ".")
		out, err := cmd.CombinedOutput()
		if err != nil {
			buildBinErr = fmt.Errorf("go build .: %w\n%s", err, out)
			return
		}
		builtBinPath = bin
	})
	if buildBinErr != nil {
		t.Fatal(buildBinErr)
	}
	return builtBinPath
}

type cliDebugClient struct {
	t    *testing.T
	conn net.Conn
	r    *bufio.Reader
}

func newCLIDebugClient(t *testing.T, conn net.Conn) *cliDebugClient {
	t.Helper()
	return &cliDebugClient{
		t:    t,
		conn: conn,
		r:    bufio.NewReader(conn),
	}
}

func (c *cliDebugClient) close() {
	_ = c.conn.Close()
}

func (c *cliDebugClient) send(line string) {
	c.t.Helper()
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c.conn, line+"\n"); err != nil {
		c.t.Fatalf("send %q: %v", line, err)
	}
}

func (c *cliDebugClient) readLine() string {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := c.r.ReadString('\n')
	if err != nil {
		c.t.Fatalf("readLine: %v", err)
	}
	return strings.TrimRight(line, "\r\n")
}

func (c *cliDebugClient) expectOK() {
	c.t.Helper()
	if got := c.readLine(); got != "200 OK" {
		c.t.Fatalf("got %q, want %q", got, "200 OK")
	}
}

func (c *cliDebugClient) readLengthPrefixed(prefix string) string {
	c.t.Helper()
	header := c.readLine()
	if !strings.HasPrefix(header, prefix) {
		c.t.Fatalf("header = %q, want prefix %q", header, prefix)
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(header, prefix)))
	if err != nil {
		c.t.Fatalf("parse length in %q: %v", header, err)
	}
	buf := make([]byte, n)
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c.r, buf); err != nil {
		c.t.Fatalf("readFull(%d) after %q: %v", n, header, err)
	}
	return string(buf)
}

func readListeningAddr(t *testing.T, r io.Reader) string {
	t.Helper()
	const prefix = "golua: debugger listening on "
	sc := bufio.NewScanner(r)
	ch := make(chan string, 1)
	go func() {
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, prefix) {
				ch <- strings.TrimSpace(strings.TrimPrefix(line, prefix))
				return
			}
		}
		close(ch)
	}()
	select {
	case addr, ok := <-ch:
		if !ok || addr == "" {
			t.Fatal("stderr closed before debugger listening banner appeared")
		}
		return addr
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for debugger listening banner")
		return ""
	}
}

func TestCLIDebugConnectWaitFullSession(t *testing.T) {
	bin := goluaBinary(t)
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "app.lua")
	src := `g = 10
local function bump(n)
  g = g + n
  return g
end
local out = bump(5)
print("OUT=" .. tostring(out))
`
	if err := os.WriteFile(scriptPath, []byte(src), 0644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	cmd := exec.Command(bin, "-debug-connect", ln.Addr().String(), "-debug-wait", scriptPath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start golua: %v", err)
	}

	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := ln.Accept()
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("accept: %v (stderr: %s)", err, stderr.String())
	}
	c := newCLIDebugClient(t, conn)
	defer c.close()

	// HELLO probe (verify capabilities.locals = true)
	c.send("HELLO")
	if line := c.readLine(); !strings.HasPrefix(line, "200 OK ") || !strings.Contains(line, "golua") || !strings.Contains(line, "locals=true") {
		t.Fatalf("HELLO = %q", line)
	}

	// BASEDIR + Probe E STACK before RUN
	c.send("BASEDIR " + dir + "/")
	c.expectOK()
	c.send("STACK -- {maxlevel=1}")
	stackBefore := c.readLine()
	if !strings.HasPrefix(stackBefore, "200 OK ") || !strings.Contains(stackBefore, `"app.lua"`) {
		t.Fatalf("STACK before RUN = %q, want BASEDIR-relative app.lua frame", stackBefore)
	}

	// Breakpoint inside bump() on line 3 (`g = g + n`)
	c.send("SETB app.lua 3")
	c.expectOK()
	c.send("RUN")
	c.expectOK()
	if got := c.readLine(); got != "202 Paused app.lua 3" {
		t.Fatalf("bp pause = %q, want 202 Paused app.lua 3", got)
	}

	// Inspect local parameter `n` via STACK (enabled by rt.WithDebugInfo() in CLI)
	c.send("STACK -- {maxlevel=1}")
	stackInBump := c.readLine()
	if !strings.HasPrefix(stackInBump, "200 OK ") || !strings.Contains(stackInBump, `n={5,"5"}`) {
		t.Fatalf("STACK in bump = %q, want local n={5,\"5\"}", stackInBump)
	}

	// Mutate global g and local parameter n via EXEC, then OVER to line 4 (`return g`)
	c.send("EXEC g = 100; n = 7")
	_ = c.readLengthPrefixed("200 OK ")
	c.send("OVER")
	c.expectOK()
	if got := c.readLine(); got != "202 Paused app.lua 4" {
		t.Fatalf("OVER pause = %q, want 202 Paused app.lua 4", got)
	}
	c.send("EXEC return g, n")
	evalBody := c.readLengthPrefixed("200 OK ")
	if !strings.Contains(evalBody, "107") || !strings.Contains(evalBody, "7") {
		t.Fatalf("EXEC return g, n = %q, want 107 and 7", evalBody)
	}

	// Enable OUTPUT stdout c (copy to both controller and process stdout)
	c.send("OUTPUT stdout c")
	c.expectOK()
	c.send("RUN")
	c.expectOK()
	outBody := c.readLengthPrefixed("204 Output stdout ")
	if !strings.Contains(outBody, "OUT=107") {
		t.Fatalf("204 Output stdout = %q, want OUT=107", outBody)
	}

	if err := cmd.Wait(); err != nil {
		t.Fatalf("golua exited with error: %v\nstderr: %s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "OUT=107") {
		t.Fatalf("process stdout = %q, want OUT=107", stdout.String())
	}
}

func TestCLIDebugListenWait(t *testing.T) {
	bin := goluaBinary(t)
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "listen.lua")
	src := `val = 1
val = val + 2
print("VAL=" .. tostring(val))
`
	if err := os.WriteFile(scriptPath, []byte(src), 0644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	cmd := exec.Command(bin, "-debug-listen", "127.0.0.1:0", "-debug-wait", "-debug-basedir", dir, scriptPath)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("StderrPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start golua: %v", err)
	}

	addr := readListeningAddr(t, stderrPipe)
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("dial %s: %v", addr, err)
	}
	c := newCLIDebugClient(t, conn)
	defer c.close()

	c.send("STACK -- {maxlevel=1}")
	if line := c.readLine(); !strings.Contains(line, `"listen.lua"`) {
		t.Fatalf("STACK before RUN = %q, want listen.lua", line)
	}
	c.send("SETB listen.lua 2")
	c.expectOK()
	c.send("RUN")
	c.expectOK()
	if got := c.readLine(); got != "202 Paused listen.lua 2" {
		t.Fatalf("pause = %q, want 202 Paused listen.lua 2", got)
	}
	c.send("EXEC val = 40")
	_ = c.readLengthPrefixed("200 OK ")
	c.send("DONE")

	if err := cmd.Wait(); err != nil {
		t.Fatalf("golua exited with error: %v", err)
	}
	if got := strings.TrimSpace(stdout.String()); got != "VAL=42" {
		t.Fatalf("stdout = %q, want VAL=42", got)
	}
}

func TestCLIDebugListenMidRunAttachAndSuspend(t *testing.T) {
	bin := goluaBinary(t)
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "loop.lua")
	src := `running = true
want_ping = true
n = 0
while running do
  n = n + 1
  if want_ping then
    want_ping = false
    print("LOOP_RUNNING")
    io.stdout:flush()
  end
end
print("LOOP_DONE")
io.stdout:flush()
`
	if err := os.WriteFile(scriptPath, []byte(src), 0644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	// No -debug-wait: script starts spinning immediately!
	cmd := exec.Command(bin, "-debug-listen", "127.0.0.1:0", "-debug-basedir", dir, scriptPath)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("StderrPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start golua: %v", err)
	}

	stdoutLines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(stdoutPipe)
		for sc.Scan() {
			stdoutLines <- sc.Text()
		}
		close(stdoutLines)
	}()
	waitStdout := func(want string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case line, ok := <-stdoutLines:
				if !ok {
					t.Fatalf("stdout closed before %q appeared", want)
				}
				if line == want {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for stdout line %q", want)
			}
		}
	}

	addr := readListeningAddr(t, stderrPipe)
	// Wait until the Lua loop is deterministically running before attaching mid-run.
	waitStdout("LOOP_RUNNING")

	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("dial %s: %v", addr, err)
	}
	c := newCLIDebugClient(t, conn)
	defer c.close()

	// Mid-run attach arms initial StepInto pause -> STACK before RUN returns real loop frame.
	c.send("STACK -- {maxlevel=1}")
	if line := c.readLine(); !strings.HasPrefix(line, "200 OK ") || !strings.Contains(line, `"loop.lua"`) {
		t.Fatalf("mid-run STACK = %q, want loop.lua frame", line)
	}

	// Arm ping, resume, wait for loop iteration confirmation, then SUSPEND mid-run.
	c.send("EXEC want_ping = true")
	_ = c.readLengthPrefixed("200 OK ")
	c.send("RUN")
	c.expectOK()
	waitStdout("LOOP_RUNNING")
	c.send("SUSPEND")
	pauseLine := c.readLine()
	if !strings.HasPrefix(pauseLine, "202 Paused loop.lua ") {
		t.Fatalf("SUSPEND reply = %q, want 202 Paused loop.lua <line>", pauseLine)
	}

	// Flip loop guard via EXEC and release with DONE.
	c.send("EXEC running = false")
	_ = c.readLengthPrefixed("200 OK ")
	c.send("DONE")

	waitStdout("LOOP_DONE")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("golua exited with error: %v", err)
	}
}

func TestCLIDebugQuotasAndBoundedEval(t *testing.T) {
	if !rt.QuotasAvailable {
		t.Skip("quotas disabled (noquotas build tag)")
	}
	bin := goluaBinary(t)
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "quota.lua")
	src := `local s = 0
for i = 1, 10 do
  s = s + i
end
print("SUM=" .. tostring(s))
`
	if err := os.WriteFile(scriptPath, []byte(src), 0644); err != nil {
		t.Fatalf("write script: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	cmd := exec.Command(bin,
		"-cpulimit", "100000",
		"-debug-eval-cpulimit", "5000",
		"-debug-connect", ln.Addr().String(),
		"-debug-wait",
		"-debug-basedir", dir,
		scriptPath,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start golua: %v", err)
	}

	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := ln.Accept()
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("accept: %v (stderr: %s)", err, stderr.String())
	}
	c := newCLIDebugClient(t, conn)
	defer c.close()

	c.send("SETB quota.lua 3")
	c.expectOK()
	c.send("RUN")
	c.expectOK()
	if got := c.readLine(); got != "202 Paused quota.lua 3" {
		t.Fatalf("pause = %q, want 202 Paused quota.lua 3", got)
	}

	// Pause >150ms and execute a runaway EXEC; user script CPU budget must remain intact.
	time.Sleep(160 * time.Millisecond)
	c.send("EXEC while true do end")
	errBody := c.readLengthPrefixed("401 Error in Expression ")
	if errBody == "" {
		t.Fatal("expected non-empty error body for runaway EXEC")
	}

	// Subsequent valid EXEC must still succeed.
	c.send("EXEC return 2 + 2")
	okBody := c.readLengthPrefixed("200 OK ")
	if !strings.Contains(okBody, "4") {
		t.Fatalf("valid EXEC after runaway = %q, want 4", okBody)
	}

	c.send("DONE")
	if err := cmd.Wait(); err != nil {
		t.Fatalf("golua exited with error: %v\nstderr: %s", err, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != "SUM=55" {
		t.Fatalf("stdout = %q, want SUM=55", got)
	}
}

func TestCLIDebugExitErrorAndBadFlags(t *testing.T) {
	bin := goluaBinary(t)
	dir := t.TempDir()

	t.Run("exit_command", func(t *testing.T) {
		scriptPath := filepath.Join(dir, "exit.lua")
		src := `local a = 1
print("SHOULD_NOT_PRINT")
`
		if err := os.WriteFile(scriptPath, []byte(src), 0644); err != nil {
			t.Fatalf("write: %v", err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer ln.Close()

		cmd := exec.Command(bin, "-debug-connect", ln.Addr().String(), "-debug-wait", scriptPath)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start: %v", err)
		}
		_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
		conn, err := ln.Accept()
		if err != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("accept: %v (stderr: %s)", err, stderr.String())
		}
		c := newCLIDebugClient(t, conn)
		defer c.close()

		c.send("EXIT")
		c.expectOK()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("EXIT should exit 0, got %v (stderr: %s)", err, stderr.String())
		}
		if strings.Contains(stdout.String(), "SHOULD_NOT_PRINT") {
			t.Fatalf("script ran past EXIT: stdout=%q", stdout.String())
		}
	})

	t.Run("mutually_exclusive_flags", func(t *testing.T) {
		scriptPath := filepath.Join(dir, "noop.lua")
		if err := os.WriteFile(scriptPath, []byte("return 1\n"), 0644); err != nil {
			t.Fatalf("write: %v", err)
		}
		cmd := exec.Command(bin, "-debug-connect", "127.0.0.1:8172", "-debug-listen", "127.0.0.1:0", scriptPath)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit when both -debug-connect and -debug-listen are set; output: %s", out)
		}
		if !strings.Contains(string(out), "-debug-connect") || !strings.Contains(string(out), "-debug-listen") {
			t.Fatalf("unexpected error output: %s", out)
		}
	})

	t.Run("unhandled_error", func(t *testing.T) {
		scriptPath := filepath.Join(dir, "boom.lua")
		src := `local x = 1
error("cli kaboom!")
`
		if err := os.WriteFile(scriptPath, []byte(src), 0644); err != nil {
			t.Fatalf("write: %v", err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		defer ln.Close()

		cmd := exec.Command(bin, "-debug-connect", ln.Addr().String(), "-debug-wait", scriptPath)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("start: %v", err)
		}
		_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
		conn, err := ln.Accept()
		if err != nil {
			_ = cmd.Process.Kill()
			t.Fatalf("accept: %v (stderr: %s)", err, stderr.String())
		}
		c := newCLIDebugClient(t, conn)
		defer c.close()

		c.send("RUN")
		c.expectOK()
		errBody := c.readLengthPrefixed("401 Error in Execution ")
		if !strings.Contains(errBody, "cli kaboom!") {
			t.Fatalf("401 Error in Execution body = %q, want cli kaboom!", errBody)
		}
		if err := cmd.Wait(); err == nil {
			t.Fatal("expected non-zero exit code on unhandled Lua error")
		}
	})
}
