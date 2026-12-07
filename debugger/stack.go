package debugger

import (
	"fmt"
	"math"
	"strconv"

	rt "github.com/internetisalie/golua/runtime"
)

// VarEntry represents a single local variable or upvalue captured from a stack frame.
type VarEntry struct {
	Name    string
	Value   rt.Value
	Display string
}

// FrameInfo represents a single frame in a paused VM's call stack.
type FrameInfo struct {
	Name        string
	File        string // BASEDIR-relative normalized path (MobDebug STACK frame field 2)
	LineDefined int32
	CurrentLine int32
	What        string
	NameWhat    string
	ShortSource string
	Locals      []VarEntry
	Upvalues    []VarEntry
}

// stackDepth returns the depth of continuation c in its thread's call chain
// with zero heap allocations.
func stackDepth(c rt.Cont) int {
	depth := 0
	for ; c != nil; c = c.Parent() {
		depth++
	}
	return depth
}

// findStackFrame returns the continuation of the 1-based frame level as
// numbered by collectStack (and so by MobDebug STACK): every continuation
// with debug info counts, Go frames included, like debug.getinfo levels where
// C functions are levels too. level < 1 means 1. It returns
// ErrInvalidStackLevel when level is past the bottom of the stack.
func findStackFrame(top rt.Cont, level int) (rt.Cont, error) {
	if level < 1 {
		level = 1
	}
	idx := 0
	for c := top; c != nil; c = c.Parent() {
		if c.DebugInfo() == nil {
			continue
		}
		idx++
		if idx == level {
			return c, nil
		}
	}
	return nil, ErrInvalidStackLevel
}

// collectStack builds the full []FrameInfo snapshot for a paused target.
// Must be called on the target VM's goroutine while paused.
func (tgt *target) collectStack(top rt.Cont, baseDir string, baseDirGen uint64, caseInsensitive bool) []FrameInfo {
	var frames []FrameInfo
	for c := top; c != nil; c = c.Parent() {
		info := c.DebugInfo()
		if info == nil {
			continue
		}
		unwrapped := rt.UnwrapCont(c)
		displayFile := info.Source
		if lc, ok := unwrapped.(*rt.LuaCont); ok && lc.Closure != nil {
			displayFile, _ = tgt.normalizeCodePath(lc.Closure.Code, baseDir, baseDirGen, caseInsensitive)
		} else if info.Source != "" {
			displayFile, _ = tgt.normalizeRawPath(info.Source, baseDir, caseInsensitive)
		}

		frame := FrameInfo{
			Name:        info.Name,
			File:        displayFile,
			LineDefined: info.LineDefined,
			CurrentLine: info.CurrentLine,
			What:        info.What,
			NameWhat:    info.NameWhat,
			ShortSource: info.ShortSource,
		}

		if lc, ok := unwrapped.(*rt.LuaCont); ok && lc.Closure != nil {
			frame.Locals = collectLocals(lc)
			frame.Upvalues = collectUpvalues(lc.Closure)
		} else if !ok {
			// Go functions have no current line; debug.getinfo reports -1 for
			// C functions (currentline and linedefined).
			if frame.CurrentLine == 0 {
				frame.CurrentLine = -1
			}
			if frame.LineDefined == 0 {
				frame.LineDefined = -1
			}
		}
		frames = append(frames, frame)
	}
	return frames
}

func collectLocals(lc *rt.LuaCont) []VarEntry {
	if lc == nil {
		return nil
	}
	slots := lc.ActiveLocals()
	varargs := lc.Varargs()
	if len(slots) == 0 && len(varargs) == 0 {
		return nil
	}
	locals := make([]VarEntry, 0, len(slots)+len(varargs))
	for _, s := range slots {
		if s.Name == "" || s.Name[0] == '(' {
			continue
		}
		locals = append(locals, VarEntry{
			Name:    s.Name,
			Value:   s.Value,
			Display: SafeValueDisplay(s.Value),
		})
	}
	for i, v := range varargs {
		locals = append(locals, VarEntry{
			Name:    fmt.Sprintf("(vararg %d)", i+1),
			Value:   v,
			Display: SafeValueDisplay(v),
		})
	}
	return locals
}

func collectUpvalues(clos *rt.Closure) []VarEntry {
	if clos == nil || clos.Code == nil {
		return nil
	}
	n := int(clos.Code.UpvalueCount)
	if n == 0 {
		return nil
	}
	var ups []VarEntry
	for i := 0; i < n && i < len(clos.Code.UpNames); i++ {
		name := clos.Code.UpNames[i]
		if name == "" || name[0] == '(' {
			continue
		}
		val := clos.GetUpvalue(i)
		ups = append(ups, VarEntry{
			Name:    name,
			Value:   val,
			Display: SafeValueDisplay(val),
		})
	}
	return ups
}

// SafeValueDisplay formats a Lua value as a display string without invoking
// user __tostring metamethods or mutating VM state.
func SafeValueDisplay(v rt.Value) string {
	switch v.Type() {
	case rt.NilType:
		return "nil"
	case rt.BoolType:
		if v.AsBool() {
			return "true"
		}
		return "false"
	case rt.IntType:
		return strconv.FormatInt(v.AsInt(), 10)
	case rt.FloatType:
		f := v.AsFloat()
		if math.IsNaN(f) {
			return "nan"
		}
		if math.IsInf(f, 1) {
			return "inf"
		}
		if math.IsInf(f, -1) {
			return "-inf"
		}
		return strconv.FormatFloat(f, 'g', -1, 64)
	case rt.StringType:
		return v.AsString()
	case rt.TableType:
		return fmt.Sprintf("table: %p", v.AsTable())
	case rt.FunctionType:
		return fmt.Sprintf("function: %p", v.AsCallable())
	case rt.ThreadType:
		return fmt.Sprintf("thread: %p", v.AsThread())
	case rt.UserDataType:
		return fmt.Sprintf("userdata: %p", v.AsUserData())
	default:
		return fmt.Sprintf("%v", v)
	}
}
