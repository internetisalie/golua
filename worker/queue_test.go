package worker_test

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	rt "github.com/internetisalie/golua/runtime"
	"github.com/internetisalie/golua/worker"
)

func newTestQueue(t *testing.T, capacity int, cfg worker.Config) *worker.Queue {
	t.Helper()
	if !rt.QuotasAvailable {
		t.Skip("workers require quotas")
	}
	e, err := worker.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	q, err := e.Queue(capacity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		q.Close()
		if err := q.Wait(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return q
}

func queueCall(id string) worker.Call {
	return worker.Call{ID: id, Name: "echo", Input: id, Source: []byte(`return function(x) return x end`)}
}

func submitJob(t *testing.T, q *worker.Queue, ctx context.Context, call worker.Call) *worker.Job {
	t.Helper()
	j, err := q.Submit(ctx, call)
	if err != nil || j == nil || j.ID() != call.ID {
		t.Fatalf("Submit(%q): job %p, error %v", call.ID, j, err)
	}
	return j
}

func checkClaim(t *testing.T, q *worker.Queue, j *worker.Job, value worker.Value, err error) {
	t.Helper()
	out, ok := q.Next()
	if !ok || out.Job != j || out.Value != value || !errors.Is(out.Err, err) {
		t.Fatalf("Next() = (%+v, %t), want job %p (%q), value %v, error %v", out, ok, j, j.ID(), value, err)
	}
}

func checkNoWake(t *testing.T, q *worker.Queue) {
	t.Helper()
	select {
	case _, ok := <-q.Ready():
		t.Fatalf("unexpected wake (channel open: %t)", ok)
	default:
	}
}

func TestQueueCapacity(t *testing.T) {
	if !rt.QuotasAvailable {
		if q, err := new(worker.Executor).Queue(1); q != nil || !errors.Is(err, rt.ErrContextUnsupported) {
			t.Fatalf("queue without quotas: %p, %v", q, err)
		}
		return
	}
	e, err := worker.New(worker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{-1, 0} {
		if q, err := e.Queue(n); q != nil || !errors.Is(err, worker.ErrConfig) {
			t.Fatalf("Queue(%d) = %p, %v", n, q, err)
		}
	}
}

func TestQueueHostGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		release := make(chan struct{})
		calls := 0
		q := newTestQueue(t, 2, worker.Config{Install: func(context.Context, *rt.Runtime) error {
			calls++
			if calls == 1 {
				<-release
				runtime.Goexit()
			}
			return nil
		}})
		bad := submitJob(t, q, ctx, queueCall("exit"))
		good := submitJob(t, q, ctx, queueCall("second"))
		close(release)
		synctest.Wait()
		checkClaim(t, q, bad, nil, worker.ErrHost)
		checkClaim(t, q, good, "second", nil)
	})
}

func TestQueueFIFOAndBoundedDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		defer release()
		starts := 0
		q := newTestQueue(t, 4, worker.Config{Install: func(context.Context, *rt.Runtime) error {
			starts++
			<-gate
			return nil
		}})
		bad := queueCall("bad")
		bad.Input = func() {}
		if j, err := q.Submit(ctx, bad); j != nil || !errors.Is(err, worker.ErrInput) {
			t.Fatalf("invalid input: %p, %v", j, err)
		}
		stopped, stop := context.WithCancel(ctx)
		stop()
		if j, err := q.Submit(stopped, queueCall("stopped")); j != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled submission: %p, %v", j, err)
		}
		first := submitJob(t, q, ctx, queueCall("first"))
		synctest.Wait()
		second := submitJob(t, q, ctx, queueCall("duplicate"))
		call := queueCall("duplicate")
		input := map[string]any{"key": "frozen"}
		call.Input = input
		call.Source = []byte(`return function(x) return x.key end`)
		third := submitJob(t, q, ctx, call)
		input["key"] = "modified"
		clear(call.Source)
		second.Cancel()
		fourth := submitJob(t, q, ctx, queueCall("fourth"))
		full := func() {
			t.Helper()
			if j, err := q.Submit(ctx, queueCall("extra")); j != nil || !errors.Is(err, worker.ErrFull) {
				t.Fatalf("full queue: %p, %v", j, err)
			}
		}
		synctest.Wait()
		full()
		checkNoWake(t, q)
		if _, ok := q.Next(); ok || starts != 1 {
			t.Fatalf("blocked head: claimed=%t, starts=%d", ok, starts)
		}
		release()
		synctest.Wait()
		if starts != 3 {
			t.Fatalf("stalled owner: %d starts, want 3", starts)
		}
		fourth.Cancel() // completed, still unclaimed
		full()
		<-q.Ready()
		checkNoWake(t, q)
		checkClaim(t, q, first, "first", nil)
		<-q.Ready() // rearmed even though no more jobs are running
		checkClaim(t, q, second, nil, context.Canceled)
		fifth := submitJob(t, q, ctx, queueCall("fifth"))
		first.Cancel() // an old handle cannot affect a newly admitted job
		synctest.Wait()
		checkClaim(t, q, third, "frozen", nil)
		checkClaim(t, q, fourth, nil, context.Canceled)
		checkClaim(t, q, fifth, "fifth", nil)
		checkNoWake(t, q)
		if _, ok := q.Next(); ok {
			t.Fatal("extra outcome")
		}
	})
}

func TestQueueCloseDuringExecution(t *testing.T) {
	for _, cancelFirst := range []bool{false, true} {
		name := "close"
		if cancelFirst {
			name = "cancel then close"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				gate := make(chan struct{})
				release := sync.OnceFunc(func() { close(gate) })
				defer release()
				starts := 0
				stopped := false
				q := newTestQueue(t, 3, worker.Config{Install: func(ctx context.Context, _ *rt.Runtime) error {
					starts++
					if starts == 2 {
						<-ctx.Done()
						stopped = true
						<-gate // hold the worker even after observing cancellation
					}
					return nil
				}})
				ready := submitJob(t, q, ctx, queueCall("ready"))
				running := submitJob(t, q, ctx, queueCall("running"))
				queued := submitJob(t, q, ctx, queueCall("queued"))
				synctest.Wait()
				if starts != 2 || stopped {
					t.Fatalf("before cancellation: starts=%d, stopped=%t", starts, stopped)
				}
				if cancelFirst {
					running.Cancel()
					running.Cancel()
					synctest.Wait()
					if !stopped {
						t.Fatal("Cancel did not signal the running job")
					}
					if j, err := q.Submit(ctx, queueCall("extra")); j != nil || !errors.Is(err, worker.ErrFull) {
						t.Fatalf("slot reused before teardown: %p, %v", j, err)
					}
				}
				q.Close()
				q.Close()
				synctest.Wait()
				if !stopped {
					t.Fatal("Close did not signal the running job")
				}
				if j, err := q.Submit(ctx, queueCall("late")); j != nil || !errors.Is(err, worker.ErrClosed) {
					t.Fatalf("closed queue: %p, %v", j, err)
				}
				checkClaim(t, q, ready, nil, context.Canceled)
				checkNoWake(t, q)
				if _, ok := q.Next(); ok {
					t.Fatal("published before teardown")
				}
				wait, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				if err := q.Wait(wait); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Wait with blocked worker: %v", err)
				}
				release()
				if err := q.Wait(ctx); err != nil || starts != 2 {
					t.Fatalf("Wait before drain: %v, starts=%d", err, starts)
				}
				checkClaim(t, q, running, nil, context.Canceled)
				checkClaim(t, q, queued, nil, context.Canceled)
				checkNoWake(t, q)
			})
		})
	}
}

func TestQueueDeadlineScopes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		starts := 0
		q := newTestQueue(t, 4, worker.Config{
			Timeout: 2 * time.Second,
			Install: func(ctx context.Context, _ *rt.Runtime) error {
				starts++
				if starts == 1 {
					<-ctx.Done()
				}
				return nil
			},
		})
		short, cancelShort := context.WithTimeout(ctx, time.Second)
		defer cancelShort()
		long, cancelLong := context.WithTimeout(ctx, 3*time.Second)
		defer cancelLong()
		first := submitJob(t, q, ctx, queueCall("timeout"))
		second := submitJob(t, q, short, queueCall("queued"))
		third := submitJob(t, q, long, queueCall("ready"))
		last := submitJob(t, q, ctx, queueCall("success"))
		<-q.Ready() // execution timeout at virtual t=2s
		synctest.Wait()
		if starts != 3 || long.Err() != nil {
			t.Fatalf("starts=%d, parent error=%v", starts, long.Err())
		}
		<-long.Done() // expire after success, before claim
		checkClaim(t, q, first, nil, worker.ErrTimeout)
		checkClaim(t, q, second, nil, context.DeadlineExceeded)
		checkClaim(t, q, third, nil, context.DeadlineExceeded)
		checkClaim(t, q, last, "success", nil)
	})
}

func TestQueueFailureDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		q := newTestQueue(t, 3, worker.Config{})
		bad := queueCall("bad")
		bad.Source = []byte(`return function(`)
		failed := submitJob(t, q, ctx, bad)
		discarded := submitJob(t, q, ctx, bad)
		last := submitJob(t, q, ctx, queueCall("success"))
		synctest.Wait()
		discarded.Cancel()
		checkClaim(t, q, failed, nil, worker.ErrCompile)
		checkClaim(t, q, discarded, nil, context.Canceled)
		checkClaim(t, q, last, "success", nil)
	})
}

// Exercise a context that calls host code during preparation or at claim.
type queueContext struct {
	context.Context
	onErr func()
}

func (c queueContext) Err() error {
	c.onErr()
	return c.Context.Err()
}

func TestQueueReentrantContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		q := newTestQueue(t, 1, worker.Config{})
		if j, err := q.Submit(queueContext{ctx, q.Close}, queueCall("race")); j != nil || !errors.Is(err, worker.ErrClosed) {
			t.Fatalf("closed during preparation: %p, %v", j, err)
		}
		other := newTestQueue(t, 1, worker.Config{})
		parent, cancel := context.WithCancel(ctx)
		defer cancel()
		c := queueContext{parent, func() {
			if parent.Err() != nil {
				other.Close()
			}
		}}
		job := submitJob(t, other, c, queueCall("claim"))
		<-other.Ready()
		cancel()
		checkClaim(t, other, job, nil, context.Canceled)
	})
}

func TestQueueConcurrentAdmissionAndClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		const capacity = 8
		q := newTestQueue(t, capacity, worker.Config{})
		var wg sync.WaitGroup
		accepted := make(chan *worker.Job, 2*capacity)
		start := make(chan struct{})
		for range 2 * capacity {
			wg.Go(func() {
				<-start
				j, err := q.Submit(ctx, queueCall("same"))
				if err == nil && j != nil {
					accepted <- j
				} else if j != nil || !errors.Is(err, worker.ErrFull) {
					t.Errorf("unexpected submission: %p, %v", j, err)
				}
			})
		}
		close(start)
		wg.Wait()
		close(accepted)
		synctest.Wait()
		want := make(map[*worker.Job]bool)
		race := make(chan struct{})
		for j := range accepted {
			want[j] = true
			wg.Go(func() { <-race; j.Cancel() })
		}
		wg.Go(func() { <-race; q.Close() })
		close(race)
		if len(want) != capacity {
			t.Fatalf("accepted %d jobs, want %d", len(want), capacity)
		}
		for range capacity {
			out, ok := q.Next()
			if !ok || !want[out.Job] {
				t.Fatalf("missing, duplicate or unknown job: %+v", out)
			}
			delete(want, out.Job)
			if !(out.Err == nil && out.Value == "same" || errors.Is(out.Err, context.Canceled) && out.Value == nil) {
				t.Fatalf("inconsistent outcome: %+v", out)
			}
		}
		wg.Wait()
		checkNoWake(t, q)
	})
}
