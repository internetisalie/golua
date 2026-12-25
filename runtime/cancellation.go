//go:build !noquotas

package runtime

import "context"

// A scope belongs to one CallWithContext. The manager is copied by value
// on push, including debugger evaluations, so descendants share the same
// countdown and can see every enclosing signal. Only the executing Lua
// thread accesses this list; cancellation needs no runtime goroutine.
type cancellationScope struct {
	parent    *cancellationScope
	ctx       context.Context
	done      <-chan struct{}
	remaining *int
	threads   map[*Thread]struct{} // goroutines promoted here
	disposing bool
}

func (m *runtimeContextManager) cancellable() bool { return m.cancelScope != nil }

func (m *runtimeContextManager) enableCancellation(ctx context.Context) func() {
	s := &cancellationScope{parent: m.cancelScope, ctx: ctx, done: ctx.Done()}
	if s.parent == nil {
		n := cpuThresholdIncrement
		s.remaining = &n
	} else {
		s.remaining = s.parent.remaining
	}
	m.cancelScope = s
	m.trackOps = true
	return s.finish
}

// recordCancellation also runs after Go resource release, when PopContext
// must finish restoring the parent before the caller sees the termination.
func (m *runtimeContextManager) recordCancellation() {
	for s := m.cancelScope; s != nil; s = s.parent {
		select {
		case <-s.done:
			err := s.ctx.Err()
			m.status = StatusKilled
			m.termination = ContextTerminationError{message: err.Error(), cause: err}
			return
		default:
		}
	}
}

func (m *runtimeContextManager) checkCancellation() {
	if m.cancelScope != nil {
		m.checkCancellationSlow()
	}
}

func (m *runtimeContextManager) checkCancellationSlow() {
	if m.cancelScope.disposing {
		// A Go binding may have recovered the disposal panic from Yield.
		panic(threadAbort{})
	}
	if m.status == StatusLive {
		m.recordCancellation()
	}
	// A binding or a zero-limit debugger eval may have recovered the panic.
	// Never replace a quota failure that was already raised.
	if m.status == StatusKilled {
		panic(m.termination)
	}
}

func (t *Thread) trackGoroutine() {
	if s := t.cancelScope; s != nil {
		if s.threads == nil {
			s.threads = make(map[*Thread]struct{})
		}
		s.threads[t] = struct{}{}
	}
}

func (t *Thread) releaseGoroutine() {
	for s := t.cancelScope; s != nil; s = s.parent {
		if _, ok := s.threads[t]; ok {
			delete(s.threads, t)
			return
		}
	}
}

// A suspended goroutine owns a Go stack, including any host defers around
// Yield. Unwind it synchronously before disposing of the scope's resources.
// Use a private receiver: the original resumer may itself have ended, and
// allocating its resume channel could hit a quota during teardown.
func (s *cancellationScope) finish() {
	if len(s.threads) == 0 {
		return
	}
	waiter := &Thread{status: ThreadOK, resumeCh: make(chan valuesError)}
	s.disposing = true
	defer func() { s.disposing = false }()
	var failure any
	for len(s.threads) != 0 {
		for t := range s.threads {
			t.caller = waiter
			t.status = ThreadOK
			t.noYieldDepth++
			t.sendResumeValues(nil, nil, threadAbort{})
			res := <-waiter.resumeCh
			if _, aborted := res.exception.(threadAbort); !aborted && failure == nil {
				failure = res.exception
			}
		}
	}
	if failure != nil {
		panic(failure)
	}
}
