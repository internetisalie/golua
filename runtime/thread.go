package runtime

import (
	"context"
	"errors"
	"sync"
	"unsafe"
)

// ThreadStatus is the type of a thread status
type ThreadStatus uint

// Available statuses for threads.
const (
	ThreadOK        ThreadStatus = 0 // Running thread
	ThreadSuspended ThreadStatus = 1 // Thread has yielded and is waiting to be resumed
	ThreadDead      ThreadStatus = 3 // Thread has finished and cannot be resumed
)

// The depth of GoFunction calls in one thread is limited by this number in
// order to avoid irrecoverable Go stack overflows.
const maxGoFunctionCallDepth = 1000

// The number of nested continuation loops (RunContinuation) active in one
// thread is limited by this number, for the same reason. A Lua function that
// the VM calls directly as a metamethod (__index, __newindex, __eq, __lt,
// __le, arithmetic, __len, __concat, __close) runs in a nested loop on the Go
// stack without going through a GoFunction, so maxGoFunctionCallDepth alone
// does not bound it: a metamethod that triggers itself would otherwise grow
// the Go stack until the process aborts.
const maxRunContinuationDepth = 1000

// Data passed between Threads via their resume channel (Thread.resumeCh).
//
// exception carries a panic to re-raise on the receiving goroutine. It can
// also request a normal coroutine close or the disposal of a suspended stack.
type valuesError struct {
	args      []Value     // arguments ot yield or resume
	err       error       // execution error
	exception interface{} // used when the thread should be closed right away
}

// A Thread is a lua thread.
//
// The mutex guarantees that if status == ThreadRunning, then caller
// is not nil.
type Thread struct {
	*Runtime
	mux         sync.Mutex
	status      ThreadStatus
	closeErr    error // Error that caused the thread to stop
	currentCont Cont  // Currently running continuation
	resumeCh    chan valuesError
	caller      *Thread // Who resumed this thread

	// Depth of GoFunction calls in the thread.  This should not exceed
	// maxGoFunctionCallDepth.  The aim is to avoid Go stack overflows that
	// cannot be recovered from (note that this does not limit recursion for Lua
	// functions).
	goFunctionCallDepth int

	// Depth of nested RunContinuation loops in the thread.  This should not
	// exceed maxRunContinuationDepth.
	runContinuationDepth int

	// Number of calls of Lua code under way that a yield cannot cross: those
	// made by a Go function declared NoYieldAcross, and those of a debug
	// hook.  While there is one the thread cannot yield.
	noYieldDepth int

	// Depth of the protected calls under way in the thread (see
	// protectedcall.go).  This should not exceed maxProtectedCallDepth.
	protectedCallDepth int

	// Depth of __call metamethod chain (Lua 5.5).  This should not exceed
	// maxCallChainLength to prevent infinite loops through chained __call metamethods.
	metacallChainDepth int

	DebugHooks

	closeStack // Stack of pending to-be-closed values

	// A light thread has no goroutine of its own: see lightthread.go, the
	// only place where these change.
	light       bool         // The thread is light
	resumed     bool         // The thread was resumed and its yield has yet to return
	closing     bool         // Closed while suspended (set by getResumeValues)
	body        Callable     // What the thread runs, until it has started
	term        *Termination // Receives what the body returns
	resumedWith []Value      // The values of that resume, which the yield returns

	// The parent pointer identifies the active context at Resume. Set only
	// while running under CallWithContext, including across promotion.
	resumeContext *runtimeContextManager
}

// NewThread creates a new thread out of a Runtime.  Its initial
// status is suspended.  Call Resume to run it.
func NewThread(r *Runtime) *Thread {
	r.RequireSize(unsafe.Sizeof(Thread{}))
	return &Thread{
		status:  ThreadSuspended,
		Runtime: r,
	}
}

// NewEvalThread creates a running, non-yieldable thread out of a Runtime for
// executing debugger evaluations (such as EXEC or watch expressions).
// Because its status is ThreadOK and noYieldDepth is 1, attempting to call
// coroutine.yield() returns a normal Lua error instead of panicking, and
// creating, resuming, or closing child coroutines inside the evaluation works
// cleanly.
func NewEvalThread(r *Runtime) *Thread {
	r.RequireSize(unsafe.Sizeof(Thread{}))
	return &Thread{
		status:       ThreadOK,
		noYieldDepth: 1,
		Runtime:      r,
	}
}

// UncatchableError may be implemented by errors that must unwind immediately
// past Lua pcall/xpcall/coroutine.resume boundaries and message handlers (for
// example, a debugger EXIT abort).
type UncatchableError interface {
	error
	Uncatchable() bool
}

// IsUncatchableError reports whether err (or a wrapped error inside err)
// implements UncatchableError with Uncatchable() == true.
func IsUncatchableError(err error) bool {
	if err == nil {
		return false
	}
	var ue UncatchableError
	return errors.As(err, &ue) && ue.Uncatchable()
}

const (
	resumeChannelSize  = 100 // Estimated channel size; retained by the thread.
	goroutineStackSize = 2 << 10
)

// ensureResumeCh makes the channel that the thread waits on for values from
// another thread, if it has none.  A thread needs it from when it has a
// goroutine, or waits for one that has: it must be there before the other
// goroutine can send to it.  A light thread that resumes only light threads
// never has one.
func (t *Thread) ensureResumeCh() {
	if t.resumeCh == nil {
		t.RequireSize(resumeChannelSize)
		t.resumeCh = make(chan valuesError)
	}
}

// CurrentCont returns the continuation currently running (or suspended) in the
// thread.
func (t *Thread) CurrentCont() Cont {
	return t.currentCont
}

// IsMain returns true if the thread is the runtime's main thread.
func (t *Thread) IsMain() bool {
	return t == t.mainThread
}

const maxErrorsInMessageHandler = 10

var errErrorInMessageHandler = StringValue("error in error handling")

// RunContinuation runs the continuation c in the thread. It keeps running until
// the next continuation is nil or an error occurs, in which case it returns the
// error.
func (t *Thread) RunContinuation(c Cont) error {
	return t.runContinuation(c, true)
}

// runContinuation is RunContinuation, with the choice of whether c is the
// start of a call, which the call hook is told of, or the rest of something
// that was under way (a thread that goes on in a goroutine).
func (t *Thread) runContinuation(c Cont, isCall bool) (err error) {
	// Go code is calling Lua.  If it is a function that no yield crosses,
	// the Lua code cannot yield.
	caller, _ := t.currentCont.(*GoCont)
	noYield := caller != nil && caller.noYieldAcross
	if t.light && !noYield && t.noYieldDepth == 0 {
		// The Lua code may yield: something a light thread cannot have
		// Go code waiting for.
		return errNeedsGoroutine
	}
	if t.runContinuationDepth >= maxRunContinuationDepth {
		return errors.New("stack overflow")
	}
	if noYield {
		t.noYieldDepth++
	}
	// On the way out, put back the continuation the thread was running.
	// Otherwise it stays on the termination this loop ended on, and the next
	// call from Go makes its own termination with that one as parent: a
	// chain that grows with every call and keeps all their results alive.
	//
	// Not when a coroutine's own loop ends: the coroutine is dead, and its
	// traceback shows the continuation it stopped in.
	current := t.currentCont
	t.runContinuationDepth++
	// done is set on every return after this: if it is not set when the
	// deferred function runs, a Go panic is unwinding the loop.  That is
	// told without recover(), which would stop the panic.
	done := false
	defer func() {
		if !done {
			// t.currentCont is the continuation this loop was running:
			// inner loops have put it back.
			t.triggerAbortEvent(t.currentCont)
		}
		if noYield {
			t.noYieldDepth--
		}
		t.runContinuationDepth--
		coroutineEnds := t.runContinuationDepth == 0 && t.caller != nil
		if !coroutineEnds {
			t.currentCont = current
		}
	}()

	var next Cont
	if isCall {
		t.syncDebugger()
		if err := t.triggerCallEvent(c); err != nil {
			done = true
			return err
		}
	}
	for c != nil {
		// Checked at every continuation, so twice per call: the check is
		// one load, inline, and the work only when there is some.
		if t.weakRefPool.HasPending() && t != t.gcThread {
			t.runPendingFinalizers()
		}
		t.currentCont = c
		next, err = c.RunInThread(t)
		if err != nil {
			next, err = t.contAfterError(c, err)
			if err != nil {
				done = true
				return err
			}
		}
		c = next
	}
	done = true
	return
}

// contAfterError returns the continuation to run after c has failed with
// err, or the error that the loop ends with if there is none.
//
// An error first goes to the message handler, where it happens: the
// continuation is the call of the handler.  Once it has been through that
// (it is then "handled") it goes to the protected call that c is part of, if
// there is one in this loop, and the continuation is where that call
// returns.  If there is none the loop ends, and the Go code that started it
// gets the error.
//
// A handler that fails is given its own error, and so on, a limited number
// of times.
func (t *Thread) contAfterError(c Cont, err error) (Cont, error) {
	if IsUncatchableError(err) {
		for p := protectedCallFor(c); p != nil; p = protectedCallFor(p) {
			t.protectedCallDepth = p.depth - 1
		}
		return nil, err
	}
	rtErr := ToError(err)
	if !rtErr.Handled() {
		rtErr = rtErr.AddContext(c, -1)
		handler, handlerDepth := t.messageHandlerFor(c)
		switch {
		case handlerDepth >= maxErrorsInMessageHandler:
			rtErr = newHandledError(errErrorInMessageHandler)
		case handler == nil:
			// Nothing to call: the error is handled as it is, which is
			// what running this continuation does.
			next := newMessageHandlerCont(c, rtErr.cause)
			next.Push(t.Runtime, ErrorValue(rtErr))
			return next, nil
		default:
			next := handler.Continuation(t, newMessageHandlerCont(c, rtErr.cause))
			next.Push(t.Runtime, ErrorValue(rtErr))
			return next, nil
		}
	}
	if p := protectedCallFor(c); p != nil {
		return p.caught(t, rtErr), nil
	}
	t.triggerErrorEvent(c, rtErr)
	return nil, rtErr
}

// This is to be able to close a suspended coroutine without completing it, but
// still allow cleaning up the to-be-closed variables.  If this is put on the
// resume channel of a running thread, yield will cause a panic in the goroutine
// and that will be caught in the defer() clause below.
type threadClose struct{}

// Like threadClose, but unwind only the Go stack, without running Lua.
type threadAbort struct{}

//
// Coroutine management
//

// startGoroutine starts the goroutine that the thread runs in from now on,
// which goes on with the continuation c.  If isCall is true c is the call of
// the thread's body, and if not the thread had got further than that.
func (t *Thread) startGoroutine(c Cont, isCall bool) {
	t.ensureResumeCh()
	t.RequireBytes(goroutineStackSize)
	stackBudget := t.continuationBudget()
	t.trackGoroutine()
	go func() {
		var (
			args []Value
			err  error
		)
		// Panics (including host panics) must cross the channel. A recover
		// at the invocation boundary cannot catch one on this stack.
		defer func() {
			r := recover()
			if _, closing := r.(threadClose); closing {
				r = nil
				t.closing = false
			}
			t.end(args, err, r, stackBudget)
		}()
		t.checkCancellation()
		err = t.runContinuation(c, isCall)
		args = t.term.Etc()
	}()
}

// Status returns the status of a thread (suspended, running or dead).
func (t *Thread) Status() ThreadStatus {
	return t.status
}

// Resume execution of a suspended thread.  Its status switches to
// running while its caller's status switches to suspended.
func (t *Thread) Resume(caller *Thread, args []Value) ([]Value, error) {
	if t.Runtime != nil {
		t.checkCancellation()
	}
	if t.light {
		return t.resumeLight(caller, args)
	}
	if t.status == ThreadSuspended && caller.status == ThreadOK {
		caller.ensureResumeCh()
	}
	t.mux.Lock()
	if t.status != ThreadSuspended {
		t.mux.Unlock()
		switch t.status {
		case ThreadDead:
			return nil, errors.New("cannot resume dead thread")
		default:
			return nil, errors.New("cannot resume running thread")
		}
	}
	caller.mux.Lock()
	if caller.status != ThreadOK {
		caller.mux.Unlock()
		t.mux.Unlock()
		panic("Caller of thread to resume is not running")
	}
	t.beginResume(caller)
	t.mux.Unlock()
	caller.mux.Unlock()
	t.sendResumeValues(args, nil, nil)
	return caller.getResumeValues()
}

func (t *Thread) beginResume(caller *Thread) {
	t.caller = caller
	t.status = ThreadOK
	if t.cancellable() {
		t.resumeContext = t.parent
	}
}

// Direct PushContext and PushIsolatedEvalContext do not change noYieldDepth.
// A yield would leave that frame installed on the waiting resumer.
func (t *Thread) yieldBlocked() bool {
	return t.noYieldDepth > 0 || (QuotasAvailable && t.resumeContext != nil && t.resumeContext != t.parent)
}

// Close a suspended thread.  If successful, its status switches to dead.  The
// boolean returned is true if it was possible to close the thread (i.e. it was
// suspended or already dead).  The error is non-nil if there was an error in
// the cleanup process, or if the thread had already stopped with an error
// previously.
func (t *Thread) Close(caller *Thread) (bool, error) {
	t.checkCancellation()
	if !t.light && t.status == ThreadSuspended && caller.status == ThreadOK {
		caller.ensureResumeCh()
	}
	t.mux.Lock()
	if t.status != ThreadSuspended {
		t.mux.Unlock()
		switch t.status {
		case ThreadDead:
			return true, t.closeErr
		default:
			return false, nil
		}
	}
	caller.mux.Lock()
	if caller.status != ThreadOK {
		caller.mux.Unlock()
		t.mux.Unlock()
		panic("Caller of thread to close is not running")
	}
	if t.light {
		t.mux.Unlock()
		caller.mux.Unlock()
		_ = t.endLight(nil)
		return true, nil
	}
	// The thread needs to go back to running to empty its close stack, before
	// becoming dead.
	t.caller = caller
	t.status = ThreadOK
	t.mux.Unlock()
	caller.mux.Unlock()
	t.sendResumeValues(nil, nil, threadClose{})
	_, err := caller.getResumeValues()
	return true, err
}

var errYieldAcrossGo = errors.New("attempt to yield across a Go-call boundary")

// Yield to the caller thread.  The yielding thread's status switches to
// suspended.  The caller's status must be OK.
func (t *Thread) Yield(args []Value) ([]Value, error) {
	if t.status == ThreadDead || t.yieldBlocked() {
		// Go code that cannot be suspended is waiting for the code that
		// yields: a function declared NoYieldAcross, a debug hook, or the
		// thread's own ending, which calls the __close handlers of the
		// values a dead thread had left to close.
		return nil, errYieldAcrossGo
	}
	if t.light {
		// Only a Go function declared NoYieldAcross gets here.
		return nil, errors.New("a Go function declared NoYieldAcross must yield with YieldFrom")
	}
	t.mux.Lock()
	if t.status != ThreadOK {
		t.mux.Unlock()
		panic("Thread to yield is not running")
	}
	caller := t.caller
	if caller == nil {
		t.mux.Unlock()
		return nil, errors.New("cannot yield from main thread")
	}
	caller.mux.Lock()
	if caller.status != ThreadOK {
		caller.mux.Unlock()
		t.mux.Unlock()
		panic("Caller of thread to yield is not OK")
	}
	t.status = ThreadSuspended
	t.caller = nil
	t.resumeContext = nil
	t.mux.Unlock()
	caller.mux.Unlock()
	caller.sendResumeValues(args, nil, nil)
	return t.getResumeValues()
}

// This turns off the thread, cleaning up its close stack.  The thread must be
// running.
func (t *Thread) end(args []Value, err error, exception interface{}, stackBudget continuationBudget) {
	caller := t.caller
	switch {
	case t.status != ThreadOK:
		panic("Called Thread.end on a non-running thread")
	case caller.status != ThreadOK:
		panic("Caller thread of ending thread is not OK")
	}
	// The caller is parked until the send. Keep the channel usable for
	// nested resumes in __close, and never hold either mutex across Lua.
	// The defer also catches a *new* panic during normal close or release.
	defer func() {
		if r := recover(); r != nil {
			exception = r
		}
		t.closeStack.truncate(0)
		close(t.resumeCh)
		t.status = ThreadDead
		t.caller = nil
		t.resumeContext = nil
		t.closeErr = err
		// No access to shared state after handing execution back.
		caller.sendResumeValues(args, err, exception)
	}()
	defer t.releaseGoroutine()
	defer stackBudget.release(t.Runtime, goroutineStackSize)
	t.caller = nil
	if exception == nil {
		t.noYieldDepth++
		t.checkCancellation()
		err = t.cleanupCloseStack(nil, 0, err)
		t.checkCancellation()
	}
}

func (t *Thread) call(c Callable, args []Value, next Cont) error {
	cont := c.Continuation(t, next)
	t.Push(cont, args...)
	return t.RunContinuation(cont)
}

func (t *Thread) getResumeValues() ([]Value, error) {
	res := <-t.resumeCh
	if res.exception != nil {
		switch res.exception.(type) {
		case threadClose, threadAbort:
			// Not an abort for a Debugger: see triggerAbortEvent.
			t.closing = true
		}
		panic(res.exception)
	}
	t.checkCancellation()
	return res.args, res.err
}

func (t *Thread) sendResumeValues(args []Value, err error, exception interface{}) {
	t.resumeCh <- valuesError{args: args, err: err, exception: exception}
}

//
// Calling
//

// CallContext pushes a new runtime context on the thread's runtime and attempts
// to run f() in the thread.  If the context runs out of resources while f() is
// running, all operations should abort and the CallContext should return
// immediately and not finalizing pending to-be-closed values.
//
// Otherwise (even if f() returns an error), pending to-be-closed values should
// be finalized.
//
// See quotas.md for details about this API.
func (t *Thread) CallContext(def RuntimeContextDef, f func() error) (ctx RuntimeContext, err error) {
	return t.callContext(nil, def, f)
}

// CallWithContext runs f like CallContext, with cooperative cancellation.
// Cancellation terminates Lua execution with StatusKilled and a value
// ContextTerminationError wrapping ctx.Err(). Go functions must arrange to
// interrupt their own blocking work. Only the cancel function may be called
// concurrently with execution.
//
// The call owns its finalizers and any coroutine goroutines started inside
// it. Suspended goroutines are unwound without calling Lua when it exits,
// even on success. A coroutine may not yield across a context it pushes
// while cancellation is active. Nested calls inherit all enclosing signals.
//
// A noquotas build returns ErrContextUnsupported without invoking f.
// As with CallContext, ownership of def.FSAccess transfers to the runtime,
// including on pre-cancellation or rejection.
func (t *Thread) CallWithContext(ctx context.Context, def RuntimeContextDef, f func() error) (RuntimeContext, error) {
	if !QuotasAvailable {
		_ = def.FSAccess.Close()
		return nil, ErrContextUnsupported
	}
	if ctx == nil {
		panic("runtime: nil context")
	}
	def.GCPolicy = IsolateGCPolicy
	return t.callContext(ctx, def, f)
}

func (t *Thread) callContext(signal context.Context, def RuntimeContextDef, f func() error) (ctx RuntimeContext, err error) {
	t.PushContext(def)
	c, h := t.CurrentCont(), t.closeStack.size()
	t.startCont = c
	protectedCallDepth := t.protectedCallDepth
	defer func() {
		r := recover()
		// The protected calls that f made are over, also those that a
		// termination of the context went through.
		t.protectedCallDepth = protectedCallDepth
		if r != nil {
			t.closeStack.truncate(h)
		}
		ctx = t.PopContext()
		if r != nil {
			termErr, ok := r.(ContextTerminationError)
			if !ok {
				panic(r)
			}
			err = termErr
		} else if ctx.Status() == StatusKilled {
			// Cancellation during resource release.
			err = ctx.(*runtimeContextManager).terminationError()
		}
		// This is now the parent. A child cannot catch its cancellation,
		// even if the child was already killed by a quota of its own.
		t.checkCancellation()
	}()
	if signal != nil {
		defer t.enableCancellation(signal)()
	}
	if t.cancellable() && t.caller != nil {
		// Contexts belong to the runtime. Yielding across this call
		// would leave a suspended coroutine's context on its resumer.
		t.noYieldDepth++
		defer func() { t.noYieldDepth-- }()
	}
	t.checkCancellation()
	err = f()
	t.checkCancellation()
	err = t.cleanupCloseStack(c, h, err)
	t.checkCancellation()
	if t.GCPolicy() == IsolateGCPolicy {
		t.runFinalizers(t.weakRefPool.ExtractAllMarkedFinalize())
	}
	t.checkCancellation()
	if err != nil {
		t.setStatus(StatusError)
	}
	return
}

// CallIsolatedEvalContext runs f on t inside an isolated debugger evaluation
// context with the given resource limits (all zeros means unlimited),
// recovering ContextTerminationError as a normal error and restoring the parent
// context without charging it or propagating termination.
func (t *Thread) CallIsolatedEvalContext(limits RuntimeResources, f func() error) (err error) {
	pop := t.PushIsolatedEvalContext(limits)
	c, h := t.CurrentCont(), t.closeStack.size()
	if QuotasAvailable && limits != (RuntimeResources{}) {
		t.startCont = c
	}
	protectedCallDepth := t.protectedCallDepth
	defer func() {
		r := recover()
		t.protectedCallDepth = protectedCallDepth
		if r != nil {
			t.closeStack.truncate(h)
		}
		pop()
		if r != nil {
			termErr, ok := r.(ContextTerminationError)
			if !ok {
				panic(r)
			}
			err = termErr
		}
		t.checkCancellation()
	}()
	if t.cancellable() && t.caller != nil {
		t.noYieldDepth++
		defer func() { t.noYieldDepth-- }()
	}
	t.checkCancellation()
	err = f()
	t.checkCancellation()
	err = t.cleanupCloseStack(c, h, err)
	return
}

//
// close stack operations
//

type closeStack struct {
	stack []Value
}

func (s closeStack) size() int {
	return len(s.stack)
}

func (s *closeStack) push(v Value) {
	s.stack = append(s.stack, v)
}

func (s *closeStack) pop() (Value, bool) {
	sz := len(s.stack)
	if sz == 0 {
		return NilValue, false
	}
	sz--
	v := s.stack[sz]
	s.stack[sz] = NilValue
	s.stack = s.stack[:sz]
	return v, true
}

func (s *closeStack) truncate(h int) {
	sz := len(s.stack)
	if sz > h {
		clear(s.stack[h:])
		s.stack = s.stack[:h]
	}
}

// pushToBeClosed puts v on the close stack: it is the value of a variable
// declared <close>.  It is an error if v has no __close metamethod, unless it
// is nil or false, which are closed by doing nothing.
func (t *Thread) pushToBeClosed(v Value) error {
	if Truth(v) {
		if t.metaGet(v, metaClose).IsNil() {
			return errors.New("to be closed value missing a __close metamethod")
		}
		if t.light && t.noYieldDepth == 0 {
			// Go code calls its handler, which may yield: something a
			// light thread cannot have Go code waiting for.
			return errNeedsGoroutine
		}
	}
	t.closeStack.push(v)
	return nil
}

// Truncate the close stack to size h, calling the __close metamethods in the
// context of the given continuation c and feeding them with the given error.
func (t *Thread) cleanupCloseStack(c Cont, h int, err error) error {
	if IsUncatchableError(err) {
		t.closeStack.truncate(h)
		return err
	}
	closeStack := &t.closeStack
	for closeStack.size() > h {
		t.checkCancellation()
		v, _ := closeStack.pop()
		if Truth(v) {
			// Lua 5.5: __close receives 1 arg (the object) when closing normally,
			// and 2 args (the object and the error) when closing due to an error.
			var args []Value
			if err == nil {
				args = []Value{v}
			} else {
				args = []Value{v, ErrorValue(err)}
			}
			closeErr, ok := metacall(t, v, metaClose, args, NewTerminationWith(c, 0, false))
			if !ok {
				return errors.New("to be closed value missing a __close metamethod")
			}
			if closeErr != nil {
				err = closeErr
			}
		}
	}
	return err
}

// messageHandlerCont is a continuation that handles an error message (i.e.
// turns it to handled).
type messageHandlerCont struct {
	c     Cont
	err   Value
	cause error
	done  bool
}

func newMessageHandlerCont(c Cont, cause error) *messageHandlerCont {
	return &messageHandlerCont{c: c, cause: cause}
}

var _ Cont = (*messageHandlerCont)(nil)

func (c *messageHandlerCont) DebugInfo() *DebugInfo {
	return c.c.DebugInfo()
}

func (c *messageHandlerCont) Next() Cont {
	return c.c.Next()
}

func (c *messageHandlerCont) Parent() Cont {
	return c.Next()
}

func (c *messageHandlerCont) Push(r *Runtime, v Value) {
	if !c.done {
		c.done = true
		c.err = v
	}
}

func (c *messageHandlerCont) PushEtc(r *Runtime, etc []Value) {
	if c.done || len(etc) == 0 {
		return
	}
	c.Push(r, etc[0])
}

func (c *messageHandlerCont) RunInThread(t *Thread) (Cont, error) {
	return nil, newHandledErrorWithCause(c.err, c.cause)
}
