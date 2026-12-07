package runtime

import (
	"errors"
	"sync/atomic"
)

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
	HookFlagError                             // unhandled error event (Debugger only)
	HookFlagAbort                             // run loop unwound by a Go panic (Debugger only)
)

// DebugEvent identifies the kind of VM event delivered to a Debugger.
type DebugEvent uint8

const (
	DebugEventLine DebugEvent = iota + 1
	DebugEventCall
	DebugEventTailCall
	DebugEventReturn

	// DebugEventError reports an error that ends a run loop: there is no
	// pcall for it in the loop (there may be one further out, past Go code
	// that called Lua).  c is the continuation where the error happened,
	// line its current line, and Thread.CurrentError returns the error.  An
	// error that crosses several loops is reported once by each, innermost
	// first.
	DebugEventError

	// DebugEventAbort reports a run loop being unwound by a Go panic: the
	// termination of a runtime context (CPU, memory or time quota, or
	// KillContext), or a panic in Go code called from Lua.  No message
	// handler, pcall or error event sees such a panic.  It is delivered
	// while the panic unwinds, before the loop gives up its continuations: c
	// is the continuation that was running (the frame abandoned), line its
	// current line, and Thread.CurrentError returns the cause, a
	// ContextTerminationError for a terminated context and ErrRunAborted
	// otherwise (the panic value itself is for the Go code that recovers
	// it).  Each loop the panic crosses reports it, innermost first, so the
	// first event after a call from Go is the frame where the panic started.
	//
	// A Debugger must not run Lua code, panic or block for long in this
	// event.  It is not delivered when a coroutine is closed while suspended
	// (which also unwinds its loop with a panic).
	DebugEventAbort
)

// ErrRunAborted is the cause that Thread.CurrentError gives in a
// DebugEventAbort for a Go panic that is not the termination of a runtime
// context.
var ErrRunAborted = errors.New("lua run loop aborted by a Go panic")

// Debugger receives runtime-wide execution events without interfering with
// per-thread Lua debug.sethook callbacks.  Several can be attached to a
// Runtime (see Runtime.AddDebugger): each gets the events of its own mask.
//
// OnEvent runs on the thread's goroutine, with Debugger events suppressed on
// all threads of the runtime until it returns.  A non-nil error from a
// line, call, tail call or return event is raised in the thread as a Lua
// error (from the other events it is ignored), and the Debuggers attached
// after this one do not get the event.
type Debugger interface {
	OnEvent(t *Thread, c Cont, event DebugEvent, line int32) error
}

// debuggerEntry is a Debugger attached to a Runtime with its own mask.
type debuggerEntry struct {
	d    Debugger
	mask atomic.Uint32
}

// DebuggerHandle is a Debugger attached to a Runtime, returned by
// Runtime.AddDebugger.  Its methods are safe to call from any goroutine.
type DebuggerHandle struct {
	r *Runtime
	e *debuggerEntry
}

// AddDebugger attaches d to the runtime, after the Debuggers already
// attached, with the event mask mask (a combination of HookFlagLine,
// HookFlagCall, HookFlagReturn, HookFlagError and HookFlagAbort).  An event
// goes to each attached Debugger whose mask asks for it, in the order they
// were attached; the others do not see it.  Attaching, detaching and changing
// masks never disturb the other Debuggers.  Safe to call from any goroutine;
// a running thread takes the change into account at its next function call,
// loop jump or Debugger event.
func (r *Runtime) AddDebugger(d Debugger, mask DebugHookFlags) *DebuggerHandle {
	if d == nil {
		panic("AddDebugger: nil Debugger")
	}
	e := &debuggerEntry{d: d}
	e.mask.Store(uint32(mask))
	r.debuggersMu.Lock()
	defer r.debuggersMu.Unlock()
	old := r.loadDebuggers()
	list := make([]*debuggerEntry, len(old), len(old)+1)
	copy(list, old)
	list = append(list, e)
	r.debuggers.Store(&list)
	r.updateDebugMaskLocked()
	return &DebuggerHandle{r: r, e: e}
}

// SetMask changes the event mask of the Debugger.  It does nothing once the
// Debugger is removed.
func (h *DebuggerHandle) SetMask(mask DebugHookFlags) {
	r := h.r
	r.debuggersMu.Lock()
	defer r.debuggersMu.Unlock()
	if !h.attachedLocked() {
		return
	}
	h.e.mask.Store(uint32(mask))
	r.updateDebugMaskLocked()
}

// Mask returns the event mask of the Debugger (0 once it is removed).
func (h *DebuggerHandle) Mask() DebugHookFlags {
	return DebugHookFlags(h.e.mask.Load())
}

// Remove detaches the Debugger.  A callback on another goroutine that raced
// with Remove may still run (or finish) just after it returns; none starts
// later.  Removing twice does nothing.
func (h *DebuggerHandle) Remove() {
	r := h.r
	r.debuggersMu.Lock()
	defer r.debuggersMu.Unlock()
	old := r.loadDebuggers()
	list := make([]*debuggerEntry, 0, len(old))
	for _, e := range old {
		if e != h.e {
			list = append(list, e)
		}
	}
	h.e.mask.Store(0)
	if len(list) == 0 {
		r.debuggers.Store(nil)
	} else {
		r.debuggers.Store(&list)
	}
	r.updateDebugMaskLocked()
}

func (h *DebuggerHandle) attachedLocked() bool {
	for _, e := range h.r.loadDebuggers() {
		if e == h.e {
			return true
		}
	}
	return false
}

// loadDebuggers returns the attached Debuggers, a slice that is never
// modified (it is replaced as a whole).
func (r *Runtime) loadDebuggers() []*debuggerEntry {
	if p := r.debuggers.Load(); p != nil {
		return *p
	}
	return nil
}

// updateDebugMaskLocked sets the runtime's masks to the union of those of the
// attached Debuggers.  debugMask, which the VM tests on its hot paths, only
// has the bits that the dbgFlags mirror follows, so that Debuggers that only
// want errors and aborts cost the VM nothing until they happen.
func (r *Runtime) updateDebugMaskLocked() {
	var m uint32
	for _, e := range r.loadDebuggers() {
		m |= e.mask.Load()
	}
	r.debugMask.Store(m & uint32(dbgMirrorFlags))
	r.debugEventMask.Store(m)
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
// Debugger during a DebugEventError callback, or the cause of the abort during
// a DebugEventAbort callback, or nil outside such callbacks.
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

// debuggerWants reports whether an attached Debugger wants event flag f on t
// now.  It is the exact check that the dbgFlags mirror approximates.
func (t *Thread) debuggerWants(f DebugHookFlags) bool {
	return t.Runtime.debugEventMask.Load()&uint32(f) != 0 && !t.inDebuggerActive()
}

// callDebugger delivers event to the attached Debuggers whose mask has f, in
// order, stopping at the first that returns an error.
func (t *Thread) callDebugger(c Cont, event DebugEvent, f DebugHookFlags, line int32) error {
	if c == nil || t.inDebuggerActive() {
		return nil
	}
	list := t.Runtime.loadDebuggers()
	if len(list) == 0 {
		return nil
	}
	t.dbgFlags |= dbgFlagInDebugger
	t.Runtime.inDebuggerDepth.Add(1)
	t.noYieldDepth++
	defer func() {
		t.noYieldDepth--
		t.Runtime.inDebuggerDepth.Add(-1)
		t.dbgFlags &^= dbgFlagInDebugger
		// A callback may have changed a mask (e.g. to step).
		t.syncDebugger()
	}()
	for _, e := range list {
		if DebugHookFlags(e.mask.Load())&f == 0 {
			continue
		}
		if err := e.d.OnEvent(t, c, event, line); err != nil {
			return err
		}
	}
	return nil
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
		return t.callDebugger(c, DebugEventLine, HookFlagLine, l)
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
		return t.callDebugger(c, event, HookFlagCall, 0)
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
		return t.callDebugger(c, DebugEventReturn, HookFlagReturn, 0)
	}
	return nil
}

func (t *Thread) triggerErrorEvent(c Cont, err error) {
	if !t.debuggerWants(HookFlagError) {
		return
	}
	// After a message handler, c is the continuation that turned the error
	// into a handled one: report the one where the error happened.
	if m, ok := c.(*messageHandlerCont); ok {
		c = m.c
	}
	t.reportToDebugger(c, DebugEventError, HookFlagError, err)
}

// triggerAbortEvent is called by a run loop that a Go panic unwinds, with
// the continuation that it was running.
func (t *Thread) triggerAbortEvent(c Cont) {
	if t.closing || !t.debuggerWants(HookFlagAbort) {
		return
	}
	err := t.Runtime.terminationError()
	if err == nil {
		err = ErrRunAborted
	}
	t.reportToDebugger(c, DebugEventAbort, HookFlagAbort, err)
}

// reportToDebugger delivers an error or abort event, with err available to
// the callbacks as Thread.CurrentError.
func (t *Thread) reportToDebugger(c Cont, event DebugEvent, f DebugHookFlags, err error) {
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
	_ = t.callDebugger(c, event, f, line)
}
