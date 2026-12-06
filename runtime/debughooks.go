package runtime

import "sync/atomic"

/*
Debug hooks.  For call/return, it's a bit complicated.  The logic is split
between

- LuaCont.RunInThread(): when exiting, a call / tailcall / return event is
  emitted
- GoCont.RuntInThread(): when exiting, a return event is emitted
- Thread.RunContinuation: at the start (before the loop), a call event is
  emitted

It's unfortunate it has to be split like this but I cannot find a better
approach.
*/

// DebugHookFlags is the type of representing a set of debug hooks.
type DebugHookFlags uint8

const (
	hookFlagInHook DebugHookFlags = 1 << iota // This flag allows knowing when we are in hook callback
	HookFlagCall                              // call hook
	HookFlagReturn                            // return hook
	HookFlagLine                              // line hook
	HookFlagCount                             // count hook
	HookFlagError                             // unhandled error event (for attached Debugger)
)

// DebugEvent identifies the kind of VM event delivered to a Debugger.
type DebugEvent uint8

const (
	DebugEventLine DebugEvent = iota + 1
	DebugEventCall
	DebugEventTailCall
	DebugEventReturn
	DebugEventError
)

// Debugger receives runtime-wide execution events without interfering with
// per-thread Lua debug.sethook callbacks.
type Debugger interface {
	OnEvent(t *Thread, c Cont, event DebugEvent, line int32) error
}

type debuggerHolder struct {
	d Debugger
}

// SetDebugger attaches or detaches a runtime-wide Debugger and configures the
// initial event mask.  Passing d == nil detaches the debugger and clears the
// mask.  Safe to call concurrently from another goroutine.
func (r *Runtime) SetDebugger(d Debugger, mask DebugHookFlags) {
	if d == nil {
		r.debugMask.Store(0)
		r.debugger.Store(nil)
		return
	}
	r.debugger.Store(&debuggerHolder{d: d})
	r.debugMask.Store(uint32(mask))
}

// SetDebugMask updates the active Debugger event mask atomically.  If no
// Debugger is attached, the mask remains 0.  Safe to call concurrently from
// another goroutine.
func (r *Runtime) SetDebugMask(mask DebugHookFlags) {
	if r.debugger.Load() == nil {
		r.debugMask.Store(0)
		return
	}
	r.debugMask.Store(uint32(mask))
}

// DebugHooks contains data specifying a debug hooks configuration.
type DebugHooks struct {
	DebugHookFlags DebugHookFlags // hooks enabled

	// dbgFlags is thread state for the runtime-wide Debugger, kept here so
	// that it lives in the padding after DebugHookFlags and costs a Thread
	// nothing.  Its HookFlagLine, HookFlagCall and HookFlagReturn bits
	// mirror the Debugger's event mask (cleared while the thread runs
	// debugger-internal code), so that the VM checks for Lua hooks and the
	// Debugger with one test of (DebugHookFlags|dbgFlags).  The mirror is
	// refreshed by syncDebugger and may be stale: a set bit only sends the
	// VM to a slow path that checks again.  SetupHooks preserves it.
	dbgFlags DebugHookFlags

	HookLineCount int   // number of lines for count hook
	Hook          Value // The hook callback
}

// dbgFlagInDebugger, in dbgFlags, marks a thread running debugger-internal
// code (a Debugger callback, or an evaluation for one).
const dbgFlagInDebugger DebugHookFlags = 1 << 7

// dbgMirrorFlags are the bits of dbgFlags that mirror the Debugger mask.
const dbgMirrorFlags = HookFlagCall | HookFlagReturn | HookFlagLine

func (h *DebugHooks) callHook(t *Thread, c Cont, args ...Value) error {
	if h.DebugHookFlags&hookFlagInHook != 0 || c == nil {
		return nil
	}
	// A hook cannot yield: it is called from Go, from the middle of what
	// the thread is doing.
	h.DebugHookFlags |= hookFlagInHook
	t.noYieldDepth++
	defer func() {
		t.noYieldDepth--
		h.DebugHookFlags &= ^hookFlagInHook
	}()
	term := NewTerminationWith(c, 0, false)
	return Call(t, h.Hook, args, term)
}

// SetupHooks configures the debug hooks to use.  It does nothing if we are in a
// hook callback.
func (h *DebugHooks) SetupHooks(newHooks DebugHooks) {
	if h.DebugHookFlags&hookFlagInHook != 0 {
		return
	}
	dbg := h.dbgFlags
	*h = newHooks
	h.dbgFlags = dbg
}

var (
	callHookString     = StringValue("call")
	tailCallHookString = StringValue("tail call")
	returnHookString   = StringValue("return")
	lineHookString     = StringValue("line")
)

// Important for this function to inline.
func (h *DebugHooks) triggerCall(t *Thread, c Cont) error {
	if h.DebugHookFlags&HookFlagCall == 0 {
		return nil
	}
	return h.callHook(t, c, callHookString)
}

// Important for this function to inline.
func (h *DebugHooks) triggerTailCall(t *Thread, c Cont) error {
	if h.DebugHookFlags&HookFlagCall == 0 {
		return nil
	}
	return h.callHook(t, c, tailCallHookString)
}

// Important for this function to inline.
func (h *DebugHooks) triggerReturn(t *Thread, c Cont) error {
	if h.DebugHookFlags&HookFlagReturn == 0 {
		return nil
	}
	return h.callHook(t, c, returnHookString)
}

// Important for this function to inline.
func (h *DebugHooks) triggerLine(t *Thread, c Cont, l int32) error {
	if h.DebugHookFlags&HookFlagLine == 0 || l <= 0 {
		return nil
	}
	return h.callHook(t, c, lineHookString, IntValue(int64(l)))
}

// Important for this function to inline.
func (h *DebugHooks) areFlagsEnabled(flags DebugHookFlags) bool {
	return h.DebugHookFlags&hookFlagInHook == 0 && h.DebugHookFlags&flags != 0
}

// EnterDebugger marks the runtime as executing debugger-internal Lua code
// (such as EXEC or watch evaluations), suppressing Debugger callbacks across
// all threads (including coroutines created during evaluation) until the
// returned leave function is called.
func (r *Runtime) EnterDebugger() func() {
	r.inDebuggerDepth.Add(1)
	var left atomic.Bool
	return func() {
		if left.CompareAndSwap(false, true) {
			r.inDebuggerDepth.Add(-1)
		}
	}
}

func (t *Thread) inDebuggerActive() bool {
	return t.dbgFlags&dbgFlagInDebugger != 0 || t.Runtime.inDebuggerDepth.Load() > 0
}

// InDebugger reports whether t is currently executing inside a Debugger
// callback or debugger evaluation.
func (t *Thread) InDebugger() bool {
	return t.inDebuggerActive()
}

// SetInDebugger marks t as running debugger-internal Lua code (such as EXEC or
// watch evaluations) so Debugger events are suppressed on t.
func (t *Thread) SetInDebugger(v bool) {
	if v {
		t.dbgFlags |= dbgFlagInDebugger
	} else {
		t.dbgFlags &^= dbgFlagInDebugger
	}
	t.syncDebugger()
}

// CurrentError returns the unhandled error currently being reported to a
// Debugger during a DebugEventError callback, or nil outside such a callback.
func (t *Thread) CurrentError() error {
	if t.dbgFlags&dbgFlagInDebugger == 0 {
		return nil
	}
	t.Runtime.debugErrMu.Lock()
	defer t.Runtime.debugErrMu.Unlock()
	return t.Runtime.debugErrs[t]
}

// syncDebugger refreshes the Debugger mirror in t.dbgFlags.  It is called
// where the VM can afford it (entering a Lua frame, jumping back, after a
// Debugger callback), so that a Debugger attached or reconfigured from
// another goroutine takes effect.
//
// Important for this function to inline.
func (t *Thread) syncDebugger() {
	if t.Runtime.debugMask.Load() != 0 || t.dbgFlags&dbgMirrorFlags != 0 {
		t.syncDebuggerSlow()
	}
}

//go:noinline
func (t *Thread) syncDebuggerSlow() {
	f := t.dbgFlags & dbgFlagInDebugger
	if !t.inDebuggerActive() {
		f |= DebugHookFlags(t.Runtime.debugMask.Load()) & dbgMirrorFlags
	}
	t.dbgFlags = f
}

// mayHook reports whether any Lua hook or Debugger may be on.  It is the
// cheap test made before loopedBack.
//
// Important for this function to inline.
func (t *Thread) mayHook() bool {
	return uint32(t.DebugHookFlags|t.dbgFlags)|t.Runtime.debugMask.Load() != 0
}

// loopedBack is called when the VM jumps back and mayHook is true.  It
// refreshes the Debugger mirror and reports whether line events may be
// wanted, in which case the line must be reported again even if it is
// unchanged (as a loop on a single line runs it again).
func (t *Thread) loopedBack() bool {
	t.syncDebuggerSlow()
	return (t.DebugHookFlags|t.dbgFlags)&HookFlagLine != 0
}

// debuggerWants reports whether the attached Debugger wants event flag f on
// t now.  It is the exact check that the dbgFlags mirror approximates.
func (t *Thread) debuggerWants(f DebugHookFlags) bool {
	return t.Runtime.debugMask.Load()&uint32(f) != 0 && !t.inDebuggerActive()
}

func (t *Thread) callDebugger(c Cont, event DebugEvent, line int32) error {
	if c == nil || t.inDebuggerActive() {
		return nil
	}
	h := t.Runtime.debugger.Load()
	if h == nil || h.d == nil {
		return nil
	}
	t.dbgFlags |= dbgFlagInDebugger
	t.Runtime.inDebuggerDepth.Add(1)
	t.noYieldDepth++
	defer func() {
		t.noYieldDepth--
		t.Runtime.inDebuggerDepth.Add(-1)
		t.dbgFlags &^= dbgFlagInDebugger
		// The callback may have changed the mask (e.g. to step).
		t.syncDebugger()
	}()
	return h.d.OnEvent(t, c, event, line)
}

func (t *Thread) triggerLineEvent(c Cont, l int32) error {
	if l <= 0 {
		return nil
	}
	if t.DebugHooks.areFlagsEnabled(HookFlagLine) {
		if err := t.DebugHooks.triggerLine(t, c, l); err != nil {
			return err
		}
	}
	if t.debuggerWants(HookFlagLine) {
		return t.callDebugger(c, DebugEventLine, l)
	}
	return nil
}

// Important for this function to inline.
func (t *Thread) triggerCallEvent(c Cont) error {
	if (t.DebugHookFlags|t.dbgFlags)&HookFlagCall == 0 {
		return nil
	}
	return t.triggerCallEventSlow(c, DebugEventCall)
}

// Important for this function to inline.
func (t *Thread) triggerTailCallEvent(c Cont) error {
	if (t.DebugHookFlags|t.dbgFlags)&HookFlagCall == 0 {
		return nil
	}
	return t.triggerCallEventSlow(c, DebugEventTailCall)
}

func (t *Thread) triggerCallEventSlow(c Cont, event DebugEvent) error {
	if event == DebugEventTailCall {
		_ = t.DebugHooks.triggerTailCall(t, c)
	} else {
		_ = t.DebugHooks.triggerCall(t, c)
	}
	if t.debuggerWants(HookFlagCall) {
		return t.callDebugger(c, event, 0)
	}
	return nil
}

// Important for this function to inline.
func (t *Thread) triggerReturnEvent(c Cont) error {
	if (t.DebugHookFlags|t.dbgFlags)&HookFlagReturn == 0 {
		return nil
	}
	return t.triggerReturnEventSlow(c)
}

func (t *Thread) triggerReturnEventSlow(c Cont) error {
	_ = t.DebugHooks.triggerReturn(t, c)
	if t.debuggerWants(HookFlagReturn) {
		return t.callDebugger(c, DebugEventReturn, 0)
	}
	return nil
}

func (t *Thread) triggerErrorEvent(c Cont, err error) {
	if !t.debuggerWants(HookFlagError) {
		return
	}
	r := t.Runtime
	r.debugErrMu.Lock()
	prev, hadPrev := r.debugErrs[t]
	if r.debugErrs == nil {
		r.debugErrs = map[*Thread]error{}
	}
	r.debugErrs[t] = err
	r.debugErrMu.Unlock()
	defer func() {
		r.debugErrMu.Lock()
		if hadPrev {
			r.debugErrs[t] = prev
		} else {
			delete(r.debugErrs, t)
		}
		r.debugErrMu.Unlock()
	}()
	var line int32
	if c != nil {
		if info := c.DebugInfo(); info != nil {
			line = info.CurrentLine
		}
	}
	_ = t.callDebugger(c, DebugEventError, line)
}
