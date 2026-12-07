package debuglib

import (
	"errors"
	"fmt"
	"strings"

	"github.com/internetisalie/golua/lib/packagelib"
	rt "github.com/internetisalie/golua/runtime"
)

// LibLoader can load the debug lib.
var LibLoader = packagelib.Loader{
	Load: load,
	Name: "debug",
}

func load(r *rt.Runtime) (rt.Value, func()) {
	pkg := rt.NewTable()
	pkgVal := rt.TableValue(pkg)
	r.SetEnv(r.GlobalEnv(), "debug", pkgVal)

	rt.SolemnlyDeclareCompliance(
		rt.ComplyCpuSafe|rt.ComplyMemSafe|rt.ComplyTimeSafe|rt.ComplyIoSafe,

		r.SetEnvGoFunc(pkg, "gethook", gethook, 1, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "getinfo", getinfo, 3, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "getlocal", getlocal, 3, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "setlocal", setlocal, 4, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "getupvalue", getupvalue, 2, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "setupvalue", setupvalue, 3, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "upvaluejoin", upvaluejoin, 4, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "setmetatable", setmetatable, 2, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "sethook", sethook, 4, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "traceback", traceback, 3, false, rt.NoYieldAcross),
		r.SetEnvGoFunc(pkg, "upvalueid", upvalueid, 2, false, rt.NoYieldAcross),
	)

	return pkgVal, nil
}

func getinfo(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.Check1Arg(); err != nil {
		return nil, err
	}
	var (
		thread *rt.Thread
		idx    int64
		cont   rt.Cont
		what   string
		fIdx   int
	)
	thread, ok := c.Arg(0).TryThread()
	if !ok {
		thread = t
	} else {
		fIdx = 1
	}
	if c.NArgs() < 1+fIdx {
		return nil, errors.New("missing argument: f")
	}
	switch arg := c.Arg(fIdx); arg.Type() {
	case rt.IntType:
		idx = arg.AsInt()
	case rt.FunctionType:
		term := rt.NewTerminationWith(c, 0, false)
		cont = arg.AsCallable().Continuation(t, term)
	case rt.FloatType:
		var tp rt.NumberType
		idx, tp = rt.FloatToInt(arg.AsFloat())
		if tp != rt.IsInt {
			return nil, errors.New("f should be an integer or function")
		}
	default:
		return nil, errors.New("f should be an integer or function")
	}
	if cont == nil {
		cont = thread.CurrentCont()
	}
	for idx > 0 && cont != nil {
		cont = cont.Parent()
		idx--
	}
	if c.NArgs() >= 2+fIdx && !c.Arg(1+fIdx).IsNil() {
		var err error
		what, err = c.StringArg(1 + fIdx)
		if err != nil {
			return nil, err
		}
	} else {
		what = "flnStu"
	}
	next := c.Next()
	if cont == nil {
		t.Push1(next, rt.NilValue)
		return next, nil
	}
	info := cont.DebugInfo()
	if info == nil {
		t.Push1(next, rt.NilValue)
		return next, nil
	}
	nfields := 0
	for i := 0; i < len(what); i++ {
		switch what[i] {
		case 'S':
			nfields += 5
		case 'l', 'f', 't':
			nfields++
		case 'n', 'r':
			nfields += 2
		case 'u':
			nfields += 3
		case 'L':
		default:
			return nil, errors.New("invalid option")
		}
	}
	res := t.NewTableWithCapacity(0, nfields)
	for i := 0; i < len(what); i++ {
		switch what[i] {
		case 'S':
			t.SetEnv(res, "source", rt.StringValue(info.Source))
			t.SetEnv(res, "short_src", rt.StringValue(info.ShortSource))
			t.SetEnv(res, "linedefined", rt.IntValue(int64(info.LineDefined)))
			t.SetEnv(res, "lastlinedefined", rt.IntValue(int64(info.LastLineDefined)))
			t.SetEnv(res, "what", rt.StringValue(info.What))
		case 'l':
			t.SetEnv(res, "currentline", rt.IntValue(int64(info.CurrentLine)))
		case 'n':
			t.SetEnv(res, "name", rt.StringValue(info.Name))
			t.SetEnv(res, "namewhat", rt.StringValue(info.NameWhat))
		case 'u':
			t.SetEnv(res, "nups", rt.IntValue(int64(info.NumUps)))
			t.SetEnv(res, "nparams", rt.IntValue(int64(info.NumParams)))
			t.SetEnv(res, "isvararg", rt.BoolValue(info.IsVararg))
		case 'f':
			switch cc := rt.UnwrapCont(cont).(type) {
			case *rt.LuaCont:
				t.SetEnv(res, "func", rt.FunctionValue(cc.Closure))
			case *rt.GoCont:
				t.SetEnv(res, "func", rt.FunctionValue(cc.GoFunction))
			}
		case 't':
			t.SetEnv(res, "istailcall", rt.BoolValue(false))
		case 'r':
			t.SetEnv(res, "ftransfer", rt.IntValue(0))
			t.SetEnv(res, "ntransfer", rt.IntValue(0))
		case 'L':
			// Active lines table (not populated yet).
		}
	}
	t.Push1(next, rt.TableValue(res))
	return next, nil
}

func findStackCont(thread *rt.Thread, level int64) (rt.Cont, bool) {
	if level < 0 {
		return nil, false
	}
	cont := thread.CurrentCont()
	for level > 0 && cont != nil {
		cont = cont.Parent()
		level--
	}
	if cont == nil || cont.DebugInfo() == nil {
		return nil, false
	}
	return rt.UnwrapCont(cont), true
}

func getlocal(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.Check1Arg(); err != nil {
		return nil, err
	}
	thread, ok := c.Arg(0).TryThread()
	argOffset := 0
	if ok {
		argOffset = 1
	} else {
		thread = t
	}
	if err := c.CheckNArgs(argOffset + 2); err != nil {
		return nil, err
	}
	idx, err := c.IntArg(argOffset + 1)
	if err != nil {
		return nil, err
	}
	next := c.Next()
	fArg := c.Arg(argOffset)
	if fArg.Type() == rt.FunctionType {
		if clos, ok := fArg.TryClosure(); ok && clos.Code != nil {
			if idx >= 1 && idx <= int64(clos.Code.ParamCount) {
				if int(idx) <= len(clos.Code.ParamNames()) {
					t.Push1(next, rt.StringValue(clos.Code.ParamNames()[idx-1]))
					return next, nil
				}
				cur := int64(0)
				for _, lv := range clos.Code.Locals() {
					if lv.Name == "..." {
						continue
					}
					cur++
					if cur == idx {
						t.Push1(next, rt.StringValue(lv.Name))
						return next, nil
					}
				}
			}
		}
		t.Push1(next, rt.NilValue)
		return next, nil
	}
	level, err := c.IntArg(argOffset)
	if err != nil {
		return nil, err
	}
	cont, ok := findStackCont(thread, level)
	if !ok {
		return nil, fmt.Errorf("bad argument #%d to 'debug.getlocal' (level out of range)", argOffset+1)
	}
	if lc, ok := cont.(*rt.LuaCont); ok {
		if name, val, found := lc.GetLocal(int(idx)); found {
			t.Push(next, rt.StringValue(name), val)
			return next, nil
		}
	}
	t.Push1(next, rt.NilValue)
	return next, nil
}

func setlocal(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.Check1Arg(); err != nil {
		return nil, err
	}
	thread, ok := c.Arg(0).TryThread()
	argOffset := 0
	if ok {
		argOffset = 1
	} else {
		thread = t
	}
	if err := c.CheckNArgs(argOffset + 2); err != nil {
		return nil, err
	}
	level, err := c.IntArg(argOffset)
	if err != nil {
		return nil, err
	}
	idx, err := c.IntArg(argOffset + 1)
	if err != nil {
		return nil, err
	}
	val := rt.NilValue
	if c.NArgs() > argOffset+2 {
		val = c.Arg(argOffset + 2)
	}
	cont, ok := findStackCont(thread, level)
	if !ok {
		return nil, fmt.Errorf("bad argument #%d to 'debug.setlocal' (level out of range)", argOffset+1)
	}
	next := c.Next()
	if lc, ok := cont.(*rt.LuaCont); ok {
		if name, found := lc.SetLocal(int(idx), val); found {
			t.Push1(next, rt.StringValue(name))
			return next, nil
		}
	}
	t.Push1(next, rt.NilValue)
	return next, nil
}

func getupvalue(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.CheckNArgs(2); err != nil {
		return nil, err
	}
	f, err := c.ClosureArg(0)
	if err != nil {
		return nil, err
	}
	upv, err := c.IntArg(1)
	if err != nil {
		return nil, err
	}
	up := int(upv) - 1
	next := c.Next()
	if up >= 0 && up < int(f.Code.UpvalueCount) {
		t.Push(next, rt.StringValue(f.Code.UpNames[up]), f.GetUpvalue(up))
	}
	return next, nil
}

func setupvalue(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.CheckNArgs(3); err != nil {
		return nil, err
	}
	f, err := c.ClosureArg(0)
	if err != nil {
		return nil, err
	}
	upv, err := c.IntArg(1)
	if err != nil {
		return nil, err
	}
	up := int(upv) - 1
	next := c.Next()
	if up >= 0 && up < int(f.Code.UpvalueCount) {
		t.Push1(next, rt.StringValue(f.Code.UpNames[up]))
		f.SetUpvalue(up, c.Arg(2))
	}
	return next, nil
}

func upvaluejoin(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.CheckNArgs(4); err != nil {
		return nil, err
	}
	f1, err := c.ClosureArg(0)
	if err != nil {
		return nil, err
	}
	upv1, err := c.IntArg(1)
	if err != nil {
		return nil, err
	}
	f2, err := c.ClosureArg(2)
	if err != nil {
		return nil, err
	}
	upv2, err := c.IntArg(3)
	if err != nil {
		return nil, err
	}
	up1 := int(upv1) - 1
	up2 := int(upv2) - 1
	if up1 < 0 || up1 >= int(f1.Code.UpvalueCount) || up2 < 0 || up2 >= int(f2.Code.UpvalueCount) {
		return nil, errors.New("Invalid upvalue index")
	}
	f1.Upvalues[up1] = f2.Upvalues[up2]
	return c.Next(), nil
}

func upvalueid(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := c.CheckNArgs(2); err != nil {
		return nil, err
	}
	f, err := c.ClosureArg(0)
	if err != nil {
		return nil, err
	}
	upv, err := c.IntArg(1)
	if err != nil {
		return nil, err
	}
	up := int(upv) - 1
	if up < 0 || up >= int(f.Code.UpvalueCount) {
		return c.PushingNext1(t.Runtime, rt.NilValue), nil
	}
	return c.PushingNext1(t.Runtime, rt.LightUserDataValue(rt.LightUserData{Data: f.Upvalues[up]})), nil
}

func setmetatable(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	var err error
	if err = c.CheckNArgs(2); err != nil {
		return nil, err
	}
	v := c.Arg(0)
	var meta *rt.Table
	if !c.Arg(1).IsNil() {
		meta, err = c.TableArg(1)
		if err != nil {
			return nil, err
		}
	}
	t.SetRawMetatable(v, meta)
	return c.PushingNext1(t.Runtime, v), nil
}

func gethook(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	var (
		err    error
		thread = t
	)
	if c.NArgs() > 0 {
		thread, err = c.ThreadArg(0)
		if err != nil {
			return nil, err
		}
	}
	hooks := thread.DebugHooks
	return c.PushingNext(t.Runtime, hooks.Hook, rt.StringValue(getMaskString(hooks.DebugHookFlags)), rt.IntValue(int64(hooks.HookLineCount))), nil
}

func getMaskString(flags rt.DebugHookFlags) string {
	var b strings.Builder
	if flags&rt.HookFlagCall != 0 {
		b.WriteByte('c')
	}
	if flags&rt.HookFlagReturn != 0 {
		b.WriteByte('r')
	}
	if flags&rt.HookFlagLine != 0 {
		b.WriteByte('l')
	}
	return b.String()
}

func sethook(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	var (
		argOffset int
		err       error
		thread    = t
		hook      rt.Value
		mask      string
		count     int64
	)

	// Special case when resetting hook

	if c.NArgs() == 1 {
		thread, err = c.ThreadArg(0)
		if err != nil {
			return nil, err
		}
	}
	if c.NArgs() < 2 {
		thread.SetupHooks(rt.DebugHooks{})
		return c.Next(), nil
	}

	// Get arguments (at least 2)

	thread, err = c.ThreadArg(0)
	if err != nil {
		thread = t
	} else {
		if err = c.CheckNArgs(3); err != nil {
			return nil, err
		}
		argOffset = 1
	}
	hook = c.Arg(argOffset)
	mask, err = c.StringArg(argOffset + 1)
	if err != nil {
		return nil, err
	}
	if c.NArgs() > argOffset+2 {
		count, err = c.IntArg(argOffset + 2)
		if err != nil {
			return nil, err
		}
	}

	var flags rt.DebugHookFlags
	for _, r := range mask {
		switch r {
		case 'c':
			flags |= rt.HookFlagCall
		case 'r':
			flags |= rt.HookFlagReturn
		case 'l':
			flags |= rt.HookFlagLine
		}
	}
	if count < 0 {
		count = 0
	}

	thread.SetupHooks(rt.DebugHooks{
		DebugHookFlags: flags,
		HookLineCount:  int(count),
		Hook:           hook,
	})
	return c.Next(), nil
}

func traceback(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	var (
		cont            = t.CurrentCont()
		msgString       = ""
		nArgs           = c.NArgs()
		level     int64 = 1
	)
	if nArgs > 0 {
		msgIndex := 0
		arg0 := c.Arg(0)
		if arg0.Type() == rt.ThreadType {
			cont = arg0.AsThread().CurrentCont()
			msgIndex = 1
		}
		if nArgs > msgIndex {
			msg := c.Arg(msgIndex)
			if !msg.IsNil() {
				var ok bool
				msgString, ok = msg.TryString()
				if !ok {
					return c.PushingNext1(t.Runtime, msg), nil
				}
			}
		}
		if nArgs > msgIndex+1 {
			var err error
			level, err = c.IntArg(msgIndex + 1)
			if err != nil {
				return nil, err
			}
		}
	}
	for level > 0 && cont != nil {
		cont = cont.Next()
		level--
	}
	tb := rt.StringValue(t.Traceback(msgString, cont))
	return c.PushingNext1(t.Runtime, tb), nil
}

var Traceback = rt.NewGoFunction(traceback, "traceback", 3, false, rt.NoYieldAcross)
