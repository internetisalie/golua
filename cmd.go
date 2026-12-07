package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/ioutil"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/internetisalie/golua/ast"
	"github.com/internetisalie/golua/debugger"
	"github.com/internetisalie/golua/debugger/mobdebug"
	"github.com/internetisalie/golua/lib"
	"github.com/internetisalie/golua/lib/base"
	"github.com/internetisalie/golua/lib/debuglib"
	"github.com/internetisalie/golua/lib/iolib"
	rt "github.com/internetisalie/golua/runtime"
)

type luaCmd struct {
	disFlag           bool
	astFlag           bool
	unbufferedFlag    bool
	reservedGlobal    bool
	cpuLimit          uint64
	memLimit          uint64
	flags             string
	workDir           string
	exec              execFlags
	debugConnect      string
	debugListen       string
	debugWait         bool
	debugBaseDir      string
	debugEvalCPULimit uint64

	complianceFlags rt.ComplianceFlags
}

func (c *luaCmd) setFlags() {
	flag.BoolVar(&c.disFlag, "dis", false, "Disassemble source instead of running it")
	flag.BoolVar(&c.astFlag, "ast", false, "Print AST instead of running code")
	flag.BoolVar(&c.unbufferedFlag, "u", false, "Force unbuffered output")
	flag.BoolVar(&c.reservedGlobal, "G", false, "Make 'global' a reserved keyword")
	flag.Var(&c.exec, "e", "statement to execute")
	flag.StringVar(&c.workDir, "cwd", "", "run as if started in this directory (the script path is relative to it too)")
	flag.StringVar(&c.debugConnect, "debug-connect", "", "Connect outbound to a listening MobDebug controller (default for -debug-wait, e.g. \"127.0.0.1:8172\")")
	flag.StringVar(&c.debugListen, "debug-listen", "", "Listen for a dial-out MobDebug controller on addr (e.g. \"127.0.0.1:8172\" or \":0\")")
	flag.BoolVar(&c.debugWait, "debug-wait", false, "Wait for debugger connection and pause before running (defaults to -debug-connect 127.0.0.1:8172)")
	flag.StringVar(&c.debugBaseDir, "debug-basedir", "", "Base directory for debugger source paths (defaults to -cwd or current working directory)")
	flag.Uint64Var(&c.debugEvalCPULimit, "debug-eval-cpulimit", 0, "Optional CPU limit for debugger EXEC/watch evaluations (0 = unlimited)")

	if rt.QuotasAvailable {
		flag.Uint64Var(&c.cpuLimit, "cpulimit", 0, "CPU limit")
		flag.Uint64Var(&c.memLimit, "memlimit", 0, "memory limit")
		flag.StringVar(&c.flags, "flags", "", "compliance flags turned on")
	}
}

func (c *luaCmd) run() (retcode int) {
	var (
		chunkName string
		chunk     []byte
		err       error
		args      []string
		readStdin bool
		repl      bool
	)

	if c.debugConnect != "" && c.debugListen != "" {
		return fatal("Cannot specify both -debug-connect and -debug-listen")
	}
	debugConnect := c.debugConnect
	if c.debugWait && debugConnect == "" && c.debugListen == "" {
		debugConnect = mobdebug.DefaultAddr
	}
	debugEnabled := (debugConnect != "" || c.debugListen != "") && !c.astFlag && !c.disFlag

	buffered := !isaTTY(os.Stdin) || flag.NArg() > 0
	if c.unbufferedFlag {
		buffered = false
	}
	iolib.BufferedStdFiles = buffered

	if c.flags != "" {
		for _, name := range strings.Split(c.flags, ",") {
			var ok bool
			c.complianceFlags, ok = c.complianceFlags.AddFlagWithName(name)
			if !ok {
				return fatal("Unknown flag: %s", name)
			}
		}
	}

	if c.workDir != "" {
		if info, err := os.Stat(c.workDir); err != nil || !info.IsDir() {
			return fatal("Invalid -cwd: %q is not a directory", c.workDir)
		}
	}

	// Get a Lua runtime
	var rtOpts []rt.RuntimeOption
	if c.reservedGlobal {
		rtOpts = append(rtOpts, rt.WithReservedGlobal())
	}
	if debugEnabled {
		rtOpts = append(rtOpts, rt.WithDebugInfo())
	}
	r := rt.New(nil, rtOpts...)
	c.pushContext(r)

	cleanup := lib.LoadAll(r)
	defer cleanup()

	// Run finalizers before we exit
	defer r.Close(nil)

	// reportUncaught forwards an error that ended the program to an attached
	// debug controller (MobDebug "401 Error in Execution"). It must run before
	// the deferred dbgSrv.Close so the event is flushed on the socket.
	reportUncaught := func(error) {}

	if debugEnabled {
		baseDir := c.debugBaseDir
		if baseDir == "" && c.workDir != "" {
			baseDir = c.workDir
		}
		if baseDir == "" {
			baseDir, _ = os.Getwd()
		}
		if baseDir != "" && !filepath.IsAbs(baseDir) {
			if abs, absErr := filepath.Abs(baseDir); absErr == nil {
				baseDir = abs
			}
		}
		hub := debugger.NewHub(debugger.Config{
			BaseDir:         baseDir,
			CaseInsensitive: debugCaseInsensitive(runtime.GOOS),
			EvalLimits: rt.RuntimeResources{
				Cpu: c.debugEvalCPULimit,
			},
		})
		mainID := hub.Attach("main", r)
		reportUncaught = func(err error) { hub.ReportUncaughtError(mainID, err) }
		dbgSrv := mobdebug.NewServer(hub)
		cleanupStdout := dbgSrv.WrapStdout(r)
		defer cleanupStdout()
		defer dbgSrv.Close()

		if c.debugListen != "" {
			if err := dbgSrv.Listen(c.debugListen); err != nil {
				return fatal("Error starting debugger listener on %s: %s", c.debugListen, err)
			}
			fmt.Fprintf(os.Stderr, "golua: debugger listening on %s\n", dbgSrv.Addr())
			if c.debugWait {
				if err := dbgSrv.WaitForClient(context.Background()); err != nil {
					return fatal("Error waiting for debugger client: %s", err)
				}
			}
		} else {
			if c.debugWait {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				err = dbgSrv.ConnectRetry(ctx, debugConnect, 50*time.Millisecond)
				cancel()
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				err = dbgSrv.Connect(ctx, debugConnect)
				cancel()
			}
			if err != nil {
				return fatal("Error connecting to debugger controller %s: %s", debugConnect, err)
			}
		}
	}

	if len(c.exec) == 0 && flag.NArg() == 0 {
		chunkName = "<stdin>"
		readStdin = true
		repl = isaTTY(os.Stdin)
	}
	if flag.NArg() > 0 {
		chunkName = flag.Arg(0)
		chunkPath := chunkName
		if c.workDir != "" && !filepath.IsAbs(chunkPath) {
			chunkPath = filepath.Join(c.workDir, chunkPath)
		}
		chunk, err = ioutil.ReadFile(chunkPath)
		if err != nil {
			return fatal("Error reading '%s': %s", chunkName, err)
		}
		args = flag.Args()[1:]
	}

	var argVals []rt.Value
	if len(args) > 0 {
		argTable := rt.NewTable()
		argVals = make([]rt.Value, len(args))
		for i, arg := range args {
			argVal := rt.StringValue(arg)
			r.SetTable(argTable, rt.IntValue(int64(i+1)), argVal)
			argVals[i] = argVal
		}
		r.SetTable(r.GlobalEnv(), rt.StringValue("arg"), rt.TableValue(argTable))
	}

	for _, src := range c.exec {
		unit, _, err := r.CompileLuaChunk("<exec>", []byte(src))
		if err != nil {
			return fatal("Error parsing %q: %s", src, err)
		}
		clos := r.LoadLuaUnit(unit, rt.TableValue(r.GlobalEnv()))
		cerr := rt.Call(r.MainThread(), rt.FunctionValue(clos), argVals, rt.NewTerminationWith(nil, 0, false))
		if cerr != nil {
			if errors.Is(cerr, debugger.ErrDebugExit) {
				return 0
			}
			reportUncaught(cerr)
			return fatal("!!! %s", cerr.Error())
		}
	}

	if readStdin {
		if repl {
			return c.repl(r)
		}
		chunk, err = ioutil.ReadAll(os.Stdin)
		if err != nil {
			return fatal("Error reading <stdin>: %s", err)
		}
	}

	if c.astFlag {
		stat, _, err := r.ParseLuaChunk(chunkName, chunk)
		if err != nil {
			return fatal("Error parsing %s: %s", chunkName, err)
		}
		w := ast.NewIndentWriter(os.Stdout)
		stat.HWrite(w)
		return 0
	}

	if c.disFlag {
		unit, _, err := r.CompileLuaChunk(chunkName, chunk)
		if err != nil {
			return fatal("Error parsing %s: %s", chunkName, err)
		}
		unit.Disassemble(os.Stdout)
		return 0
	}

	defer func() {
		if rec := recover(); rec != nil {
			quotaExceeded, ok := rec.(rt.ContextTerminationError)
			if !ok {
				panic(r)
			}
			reportUncaught(quotaExceeded)
			fmt.Fprintf(os.Stderr, "%s\n", quotaExceeded)
			retcode = 2
		}
	}()

	clos, err := r.LoadFromSourceOrCode(chunkName, chunk, "bt", rt.TableValue(r.GlobalEnv()), true)
	if err != nil {
		return fatal("Error loading %s: %s", chunkName, err)
	}
	cerr := rt.Call(r.MainThread(), rt.FunctionValue(clos), argVals, rt.NewTerminationWith(nil, 0, false))
	if cerr != nil {
		if errors.Is(cerr, debugger.ErrDebugExit) {
			return 0
		}
		reportUncaught(cerr)
		return fatal("!!! %s", cerr.Error())
	}
	return 0
}

// debugCaseInsensitive reports whether debugger paths match case-insensitively
// on goos. MobDebug lowercases paths where the file system is case-preserving
// but case-insensitive (its iscasepreserving: Windows and macOS).
func debugCaseInsensitive(goos string) bool {
	return goos == "windows" || goos == "darwin"
}

func fatal(tpl string, args ...interface{}) int {
	fmt.Fprintf(os.Stderr, tpl+"\n", args...)
	return 1
}

func isaTTY(f *os.File) bool {
	fi, _ := f.Stat()
	return fi.Mode()&os.ModeCharDevice != 0
}

func (c *luaCmd) repl(r *rt.Runtime) int {
	reader := bufio.NewReader(os.Stdin)
	w := new(bytes.Buffer)
	for {
		if len(w.Bytes()) == 0 {
			fmt.Print("> ")
		} else {
			fmt.Print("| ")
		}
		line, err := reader.ReadBytes('\n')
		line = bytes.TrimLeft(line, ">|")
		if err == io.EOF {
			w.WriteTo(os.Stdout)
			fmt.Print(string(line))
			return 0
		}
		_, err = w.Write(line)
		if err != nil {
			return fatal("error: %s", err)
		}
		more, err := c.runChunk(r, w.Bytes())
		if !more {
			w = new(bytes.Buffer)
			if err != nil {
				fmt.Printf("!!! %s\n", err)
				if _, ok := err.(rt.ContextTerminationError); ok {
					fmt.Print("Reset limits and continue? [yN] ")
					line, err := reader.ReadString('\n')
					if err == io.EOF || strings.TrimSpace(line) != "y" {
						return 0
					}
					r.PopContext()
					c.pushContext(r)
				}
			}
		}
	}
}

func (c *luaCmd) runChunk(r *rt.Runtime, source []byte) (more bool, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			quotaExceeded, ok := rec.(rt.ContextTerminationError)
			if !ok {
				panic(r)
			}
			err = quotaExceeded
			more = false
		}
	}()
	clos, err := r.CompileAndLoadLuaChunkOrExp("<stdin>", source, rt.TableValue(r.GlobalEnv()))
	if err != nil {
		return rt.ErrorIsUnexpectedEOF(err), err
	}
	t := r.MainThread()
	term := rt.NewTerminationWith(nil, 0, true)
	cerr := rt.Call(t, rt.FunctionValue(clos), nil, term)
	if cerr == nil {
		if len(term.Etc()) > 0 {
			cerr = base.Print(t, term.Etc())
			if cerr != nil {
				return false, cerr
			}
		}
		return false, nil
	}
	return false, cerr
}

func (c *luaCmd) pushContext(r *rt.Runtime) {
	r.PushContext(rt.RuntimeContextDef{
		HardLimits: rt.RuntimeResources{
			Cpu:    c.cpuLimit,
			Memory: c.memLimit,
		},
		RequiredFlags:  c.complianceFlags,
		MessageHandler: debuglib.Traceback,
		WorkDir:        c.workDir,
	})
}

type execFlags []string

func (e *execFlags) String() string {
	return strings.Join(*e, "; ")
}

func (e *execFlags) Set(value string) error {
	*e = append(*e, value)
	return nil
}
