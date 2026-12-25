package worker

import (
	"context"
	"errors"
	"sync"
)

var (
	// ErrClosed indicates that the queue no longer accepts calls.
	ErrClosed = errors.New("worker: queue is closed")
	// ErrFull includes slots occupied by unclaimed outcomes.
	ErrFull = errors.New("worker: queue is full")
)

// Outcome is the result of one accepted job. Value is nil on failure.
type Outcome struct {
	Job   *Job
	Value Value
	Err   error
}

// Queue runs calls serially. One owner consumes outcomes with Ready and Next.
// Submission, cancellation and shutdown may run concurrently with the owner.
type Queue struct {
	executor *Executor
	capacity int
	ready    chan struct{}
	done     chan struct{}

	mu     *sync.Mutex
	work   *sync.Cond
	closed bool
	count  int
	// One FIFO holds all outstanding jobs. Everything before pending is
	// ready. pending is the running job or the next one to start.
	head, pending, tail *Job
}

// Job is an invocation handle. It remains safe to use after delivery.
type Job struct {
	id string
	// Share only the lock so a retained handle cannot keep the queue alive
	// after Next unlinks it and clears the submission and outcome.
	mu *sync.Mutex

	next     *Job
	parent   context.Context // nil once claimed
	done     <-chan struct{}
	call     Call
	cancel   context.CancelFunc // installed only while executing
	canceled bool
	value    Value
	err      error
}

// Queue starts a worker with room for capacity outstanding jobs, including
// running and completed jobs. Call Close to stop it and Wait to join it.
func (e *Executor) Queue(capacity int) (*Queue, error) {
	if err := e.check(context.Background()); err != nil {
		return nil, err
	}
	if capacity <= 0 {
		return nil, ErrConfig
	}
	q := &Queue{
		executor: e,
		capacity: capacity,
		ready:    make(chan struct{}, 1),
		done:     make(chan struct{}),
		mu:       new(sync.Mutex),
	}
	q.work = sync.NewCond(q.mu)
	go q.loop()
	return q, nil
}

func (q *Queue) admissionLocked() error {
	if q.closed {
		return ErrClosed
	}
	if q.count == q.capacity {
		return ErrFull
	}
	return nil
}

// Submit freezes the call before returning. Do not mutate it during Submit.
// The submission context covers queuing, execution and the interval before
// Next claims the result. Concurrent submissions are ordered by admission
// after preparation. A rejected call never produces an outcome.
func (q *Queue) Submit(ctx context.Context, call Call) (*Job, error) {
	q.mu.Lock()
	err := q.admissionLocked()
	q.mu.Unlock()
	if err != nil {
		return nil, err
	}
	call, err = q.executor.prepare(ctx, call)
	if err != nil {
		return nil, err
	}
	// Even context methods can call back into the queue. Cache the signal
	// so we can sample it atomically with claiming an outcome.
	done := ctx.Done()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.admissionLocked(); err != nil {
		return nil, err
	}
	j := &Job{id: call.ID, mu: q.mu, parent: ctx, done: done, call: call}
	if q.tail == nil {
		q.head = j
	} else {
		q.tail.next = j
	}
	q.tail = j
	q.count++
	if q.pending == nil {
		q.pending = j
		q.work.Signal()
	}
	return j, nil
}

// ID returns the host-supplied Call.ID. Job identity is independent of this ID.
func (j *Job) ID() string { return j.id }

// Cancel suppresses an unclaimed result without waiting for execution to
// finish. Repeated calls and calls after Next has claimed the job do nothing.
func (j *Job) Cancel() {
	j.mu.Lock()
	cancel := j.cancelLocked()
	j.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (j *Job) cancelLocked() context.CancelFunc {
	if j.parent == nil || j.canceled {
		return nil
	}
	j.canceled = true
	j.call = Call{}
	j.value, j.err = nil, context.Canceled
	return j.cancel
}

func (j *Job) parentDone() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

func (q *Queue) loop() {
	defer close(q.done)
	q.mu.Lock()
	for {
		for q.pending == nil && !q.closed {
			q.work.Wait()
		}
		j := q.pending
		if j == nil {
			q.mu.Unlock()
			return
		}
		call := j.call
		j.call = Call{}
		if !j.canceled && !j.parentDone() {
			q.mu.Unlock()
			value, err := q.execute(j, call)
			q.mu.Lock()
			j.cancel = nil
			if !j.canceled {
				j.value, j.err = value, err
			}
		}
		q.pending = j.next
		q.notifyLocked()
	}
}

func (q *Queue) execute(j *Job, call Call) (Value, error) {
	// Only Next clears parent, and it cannot claim the pending job.
	ctx, cancel := context.WithCancel(j.parent)
	defer cancel()
	q.mu.Lock()
	// Cancel or Close may have won during context construction.
	if j.canceled || j.parentDone() {
		q.mu.Unlock()
		return nil, context.Canceled
	}
	j.cancel = cancel
	q.mu.Unlock()
	// Goexit runs defers but cannot be recovered. Keep the scheduler on
	// its own stack so a binding cannot silently strand the whole FIFO.
	// The join also fences teardown before the next invocation starts.
	done := make(chan struct{})
	var value Value
	err := ErrHost
	go func() {
		defer close(done)
		value, err = q.executor.runPrepared(ctx, call)
	}()
	<-done
	return value, err
}

// Ready coalesces notifications. After a wake, call Next until empty or
// stop after a bounded batch; Next rearms the wake if more results remain.
// Ready never closes. Use Wait to observe worker teardown.
func (q *Queue) Ready() <-chan struct{} { return q.ready }

func (q *Queue) notifyLocked() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// Next claims the oldest ready outcome without waiting for execution.
// Cancel and Close replace any unclaimed outcome with context.Canceled.
// Otherwise an expired submission context takes precedence over the result.
func (q *Queue) Next() (Outcome, bool) {
	q.mu.Lock()
	if q.head == q.pending {
		q.mu.Unlock()
		return Outcome{}, false
	}
	j := q.head
	out := Outcome{Job: j, Value: j.value, Err: j.err}
	var expired context.Context
	if !j.canceled && j.parentDone() {
		expired = j.parent
	}
	q.head = j.next
	if q.head == nil {
		q.tail = nil
	}
	q.count--
	j.next, j.parent, j.done, j.value, j.err = nil, nil, nil, nil, nil
	// A polling owner may claim without first receiving the wake.
	select {
	case <-q.ready:
	default:
	}
	if q.head != q.pending {
		q.notifyLocked()
	}
	q.mu.Unlock()
	if expired != nil {
		out.Value, out.Err = nil, expired.Err()
	}
	return out, true
}

// Close stops admission and cancels all unclaimed jobs. Their outcomes
// remain available in order. Close is idempotent and does not join the worker.
func (q *Queue) Close() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.closed = true
	var cancel context.CancelFunc
	for j := q.head; j != nil; j = j.next {
		if c := j.cancelLocked(); c != nil {
			cancel = c // at most one running job
		}
	}
	q.work.Signal()
	q.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Wait waits for the worker to exit after Close, independently of delivery.
// A context error leaves responsibility for teardown with the worker.
func (q *Queue) Wait(ctx context.Context) error {
	select {
	case <-q.done:
		return nil
	default:
	}
	select {
	case <-q.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
