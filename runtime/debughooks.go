package runtime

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
	HookLineCount  int            // number of lines for count hook
	Hook           Value          // The hook callback
}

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
	*h = newHooks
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

// InDebugger reports whether t is currently executing inside a Debugger
// callback or debugger evaluation.
func (t *Thread) InDebugger() bool {
	return t.inDebugger
}

// SetInDebugger marks t as running debugger-internal Lua code (such as EXEC or
// watch evaluations) so Debugger events are suppressed on t.
func (t *Thread) SetInDebugger(v bool) {
	t.inDebugger = v
}

// CurrentError returns the unhandled error currently being reported to a
// Debugger during a DebugEventError callback, or nil outside such a callback.
func (t *Thread) CurrentError() error {
	return t.currentError
}

// Important for this function to inline.
func (t *Thread) debuggerLineActive() bool {
	return !t.inDebugger && t.Runtime.debugMask.Load()&uint32(HookFlagLine) != 0
}

// Important for this function to inline.
func (t *Thread) callOrReturnHookActive() bool {
	return t.DebugHooks.areFlagsEnabled(HookFlagCall|HookFlagReturn) ||
		(!t.inDebugger && t.Runtime.debugMask.Load()&uint32(HookFlagCall|HookFlagReturn) != 0)
}

func (t *Thread) callDebugger(c Cont, event DebugEvent, line int32) error {
	if t.inDebugger || c == nil {
		return nil
	}
	h := t.Runtime.debugger.Load()
	if h == nil || h.d == nil {
		return nil
	}
	t.inDebugger = true
	t.noYieldDepth++
	defer func() {
		t.noYieldDepth--
		t.inDebugger = false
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
	if !t.inDebugger && t.Runtime.debugMask.Load()&uint32(HookFlagLine) != 0 {
		return t.callDebugger(c, DebugEventLine, l)
	}
	return nil
}

func (t *Thread) triggerCallEvent(c Cont) error {
	if t.DebugHooks.areFlagsEnabled(HookFlagCall) {
		_ = t.DebugHooks.triggerCall(t, c)
	}
	if !t.inDebugger && t.Runtime.debugMask.Load()&uint32(HookFlagCall) != 0 {
		return t.callDebugger(c, DebugEventCall, 0)
	}
	return nil
}

func (t *Thread) triggerTailCallEvent(c Cont) error {
	if t.DebugHooks.areFlagsEnabled(HookFlagCall) {
		_ = t.DebugHooks.triggerTailCall(t, c)
	}
	if !t.inDebugger && t.Runtime.debugMask.Load()&uint32(HookFlagCall) != 0 {
		return t.callDebugger(c, DebugEventTailCall, 0)
	}
	return nil
}

func (t *Thread) triggerReturnEvent(c Cont) error {
	if t.DebugHooks.areFlagsEnabled(HookFlagReturn) {
		_ = t.DebugHooks.triggerReturn(t, c)
	}
	if !t.inDebugger && t.Runtime.debugMask.Load()&uint32(HookFlagReturn) != 0 {
		return t.callDebugger(c, DebugEventReturn, 0)
	}
	return nil
}

func (t *Thread) triggerErrorEvent(c Cont, err error) {
	if t.inDebugger || t.Runtime.debugMask.Load()&uint32(HookFlagError) == 0 {
		return
	}
	prev := t.currentError
	t.currentError = err
	defer func() { t.currentError = prev }()
	var line int32
	if c != nil {
		if info := c.DebugInfo(); info != nil {
			line = info.CurrentLine
		}
	}
	_ = t.callDebugger(c, DebugEventError, line)
}
