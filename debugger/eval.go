package debugger

import (
	"io"
	"sync"

	"github.com/internetisalie/golua/code"
	rt "github.com/internetisalie/golua/runtime"
)

const proxyCompliance = rt.ComplyCpuSafe | rt.ComplyMemSafe | rt.ComplyTimeSafe | rt.ComplyIoSafe

type watchEntry struct {
	id   int
	expr string
	unit *code.Unit
}

var (
	watchCompilerMu sync.Mutex
	watchCompiler   *rt.Runtime
)

// compileWatch syntax-checks and compiles a watch expression once into an
// immutable *code.Unit that can be safely loaded into any attached VM.
func compileWatch(expr string) (*code.Unit, error) {
	watchCompilerMu.Lock()
	defer watchCompilerMu.Unlock()
	if watchCompiler == nil {
		watchCompiler = rt.New(io.Discard)
	}
	unit, _, err := watchCompiler.CompileLuaChunk("=watch", []byte("return ("+expr+")"))
	if err != nil {
		return nil, err
	}
	return unit, nil
}

// findFrameEnv returns the _ENV local or upvalue of the frame if present
// (preserving an explicit nil _ENV), else r.GlobalEnv().
func findFrameEnv(r *rt.Runtime, lc *rt.LuaCont, clos *rt.Closure) rt.Value {
	if lc != nil {
		if val, found := lookupFrameLocal(lc, "_ENV"); found {
			return val
		}
	}
	if clos != nil && clos.Code != nil {
		n := int(clos.Code.UpvalueCount)
		for i := 0; i < n && i < len(clos.Code.UpNames); i++ {
			if clos.Code.UpNames[i] == "_ENV" {
				return clos.GetUpvalue(i)
			}
		}
	}
	return rt.TableValue(r.GlobalEnv())
}

func lookupFrameLocal(lc *rt.LuaCont, name string) (rt.Value, bool) {
	slots := lc.ActiveLocals()
	for i := len(slots) - 1; i >= 0; i-- {
		if slots[i].Name == name {
			return slots[i].Value, true
		}
	}
	return rt.NilValue, false
}

func assignFrameLocal(lc *rt.LuaCont, name string, val rt.Value) bool {
	slots := lc.ActiveLocals()
	for i := len(slots) - 1; i >= 0; i-- {
		if slots[i].Name == name {
			_, ok := lc.SetLocal(slots[i].Index, val)
			return ok
		}
	}
	return false
}

// buildFrameEnv builds a live proxy _ENV table for evaluating EXEC chunks and
// watches in the scope of frame cont. Reads and writes resolve locals ->
// upvalues -> frame _ENV / globals without mutating frame snapshots.
func buildFrameEnv(r *rt.Runtime, pausedThread *rt.Thread, targetCont rt.Cont, cfgEnv func(*rt.Thread, rt.Cont) *rt.Table) *rt.Table {
	if cfgEnv != nil {
		if custom := cfgEnv(pausedThread, targetCont); custom != nil {
			return custom
		}
	}
	lc, _ := rt.UnwrapCont(targetCont).(*rt.LuaCont)
	var clos *rt.Closure
	if lc != nil {
		clos = lc.Closure
	}
	fallbackEnv := findFrameEnv(r, lc, clos)

	indexFn := rt.NewGoFunction(func(et *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		keyVal := c.Arg(1)
		if key, ok := keyVal.TryString(); ok {
			if lc != nil {
				if val, found := lookupFrameLocal(lc, key); found {
					return c.PushingNext1(et.Runtime, val), nil
				}
			}
			if clos != nil && clos.Code != nil {
				n := int(clos.Code.UpvalueCount)
				for i := 0; i < n && i < len(clos.Code.UpNames); i++ {
					if clos.Code.UpNames[i] == key {
						return c.PushingNext1(et.Runtime, clos.GetUpvalue(i)), nil
					}
				}
			}
		}
		val, err := rt.Index(et, fallbackEnv, keyVal)
		if err != nil {
			return nil, err
		}
		return c.PushingNext1(et.Runtime, val), nil
	}, "debugger.__index", 2, false, rt.NoYieldAcross)

	newIndexFn := rt.NewGoFunction(func(et *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		keyVal := c.Arg(1)
		val := c.Arg(2)
		if key, ok := keyVal.TryString(); ok {
			if lc != nil && assignFrameLocal(lc, key, val) {
				return c.Next(), nil
			}
			if clos != nil && clos.Code != nil {
				n := int(clos.Code.UpvalueCount)
				for i := 0; i < n && i < len(clos.Code.UpNames); i++ {
					if clos.Code.UpNames[i] == key {
						clos.SetUpvalue(i, val)
						return c.Next(), nil
					}
				}
			}
		}
		if err := rt.SetIndex(et, fallbackEnv, keyVal, val); err != nil {
			return nil, err
		}
		return c.Next(), nil
	}, "debugger.__newindex", 3, false, rt.NoYieldAcross)

	rt.SolemnlyDeclareCompliance(proxyCompliance, indexFn, newIndexFn)

	mt := rt.NewTable()
	mt.Set(rt.StringValue("__index"), rt.FunctionValue(indexFn))
	mt.Set(rt.StringValue("__newindex"), rt.FunctionValue(newIndexFn))

	proxy := rt.NewTable()
	proxy.SetMetatable(mt)
	return proxy
}

// evalChunkOnVM compiles and runs chunk on the paused VM goroutine inside an
// isolated evaluation context (bounded by limits if non-zero) without touching
// the paused thread's stack or charging the paused VM's quotas.
func evalChunkOnVM(
	r *rt.Runtime,
	pausedThread *rt.Thread,
	pausedCont rt.Cont,
	frameLevel int,
	chunk string,
	limits rt.RuntimeResources,
	cfgEnv func(*rt.Thread, rt.Cont) *rt.Table,
) ([]rt.Value, error) {
	frame, err := findStackFrame(pausedCont, frameLevel)
	if err != nil {
		return nil, err
	}
	targetCont := rt.UnwrapCont(frame)

	leave := r.EnterDebugger()
	defer leave()

	evalThread := rt.NewEvalThread(r)
	evalThread.SetInDebugger(true)
	defer evalThread.SetInDebugger(false)

	var results []rt.Value
	err = evalThread.CallIsolatedEvalContext(limits, func() error {
		env := buildFrameEnv(r, pausedThread, targetCont, cfgEnv)
		clos, err := r.CompileAndLoadLuaChunk("=eval", []byte(chunk), rt.TableValue(env))
		if err != nil {
			return err
		}
		var evalArgs []rt.Value
		if lc, ok := targetCont.(*rt.LuaCont); ok {
			evalArgs = lc.Varargs()
		}
		term := rt.NewTerminationWith(nil, 0, true)
		if err := rt.Call(evalThread, rt.FunctionValue(clos), evalArgs, term); err != nil {
			return err
		}
		etc := term.Etc()
		results = make([]rt.Value, len(etc))
		copy(results, etc)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// evalWatchesOnVM evaluates compiled watches in ascending ID order on the VM
// goroutine while parent quota accounting is suspended. Errors (including quota
// termination in EvalLimits) are treated as falsy, matching MobDebug semantics.
func evalWatchesOnVM(
	r *rt.Runtime,
	pausedThread *rt.Thread,
	cont rt.Cont,
	watches []*watchEntry,
	limits rt.RuntimeResources,
	cfgEnv func(*rt.Thread, rt.Cont) *rt.Table,
) (int, bool) {
	if len(watches) == 0 {
		return 0, false
	}
	resume := r.SuspendAccounting()
	defer resume()

	leave := r.EnterDebugger()
	defer leave()

	evalThread := rt.NewEvalThread(r)
	evalThread.SetInDebugger(true)
	defer evalThread.SetInDebugger(false)

	unwrapped := rt.UnwrapCont(cont)
	env := buildFrameEnv(r, pausedThread, unwrapped, cfgEnv)
	envVal := rt.TableValue(env)
	var evalArgs []rt.Value
	if lc, ok := unwrapped.(*rt.LuaCont); ok {
		evalArgs = lc.Varargs()
	}

	for _, w := range watches {
		var matched bool
		err := evalThread.CallIsolatedEvalContext(limits, func() error {
			clos := r.LoadLuaUnit(w.unit, envVal)
			val, callErr := rt.Call1(evalThread, rt.FunctionValue(clos), evalArgs...)
			if callErr != nil {
				return callErr
			}
			matched = rt.Truth(val)
			return nil
		})
		if err == nil && matched {
			return w.id, true
		}
	}
	return 0, false
}
