//go:build !noquotas

package runtime_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/internetisalie/golua/lib"
	rt "github.com/internetisalie/golua/runtime"
)

func checkKilled(t *testing.T, got rt.RuntimeContext, err, cause error) {
	t.Helper()
	term, ok := err.(rt.ContextTerminationError)
	if got == nil || got.Status() != rt.StatusKilled || !ok || term.Unwrap() != cause || (cause != nil && !errors.Is(err, cause)) {
		t.Fatalf("got context %v, error %T %v; want killed with cause %v", got, err, err, cause)
	}
}

func TestCallWithContextBoundaries(t *testing.T) {
	r := rt.New(io.Discard)
	defer r.Close(nil)
	th := r.MainThread()
	def := rt.RuntimeContextDef{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	for _, signal := range []context.Context{ctx, expired} {
		got, err := th.CallWithContext(signal, def, func() error {
			t.Fatal("entered a pre-cancelled call")
			return nil
		})
		checkKilled(t, got, err, signal.Err())
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	got, err := th.CallWithContext(ctx, def, func() error { cancel(); return nil })
	checkKilled(t, got, err, context.Canceled)

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	got, err = th.CallWithContext(ctx, rt.RuntimeContextDef{HardLimits: rt.RuntimeResources{Cpu: 10}}, func() error {
		defer cancel() // The quota panic is already unwinding.
		th.RequireCPU(10)
		return nil
	})
	checkKilled(t, got, err, nil)
	if !strings.Contains(err.Error(), "CPU limit") {
		t.Fatal(err)
	}
}

func TestCallWithContextNested(t *testing.T) {
	r := rt.New(io.Discard)
	defer r.Close(nil)
	th := r.MainThread()
	def := rt.RuntimeContextDef{HardLimits: rt.RuntimeResources{Cpu: 1000}}
	for _, mode := range []string{"inherited", "independent", "quota", "eval", "zero eval", "recovered"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			continued := false
			got, err := th.CallWithContext(ctx, def, func() error {
				child := func() error {
					cancel()
					if mode == "quota" {
						th.RequireCPU(100)
					}
					return nil
				}
				switch mode {
				case "independent":
					_, _ = th.CallWithContext(context.Background(), def, child)
				case "eval", "zero eval":
					var limits rt.RuntimeResources
					if mode == "eval" {
						limits.Cpu = 100
					}
					_ = rt.NewEvalThread(r).CallIsolatedEvalContext(limits, child)
				case "recovered":
					func() {
						defer func() { _ = recover() }()
						cancel()
						_, _ = th.CallContext(def, child)
					}()
					return nil // the outer success check must rethrow
				default:
					_, _ = th.CallContext(rt.RuntimeContextDef{HardLimits: rt.RuntimeResources{Cpu: 100}}, child)
				}
				continued = true
				return nil
			})
			checkKilled(t, got, err, context.Canceled)
			if continued {
				t.Fatal("child swallowed parent cancellation")
			}
		})
	}
	got, err := th.CallWithContext(context.Background(), def, func() error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		child, err := th.CallWithContext(ctx, def, func() error {
			th.RequireCPU(7)
			cancel()
			return nil
		})
		checkKilled(t, child, err, context.Canceled)
		th.RequireCPU(3)
		return nil
	})
	if err != nil || got.Status() != rt.StatusDone || got.UsedResources().Cpu != 10 {
		t.Fatalf("parent after child cancellation: %v, %v", got, err)
	}
}

// Run potentially blocking cases away from the test goroutine. Only re-enter
// the runtime after the result arrives; never close it from a timeout path.
type callOutcome struct {
	ctx      rt.RuntimeContext
	err      error
	panicked any
}

func boundedCall(t *testing.T, call func() (rt.RuntimeContext, error)) callOutcome {
	t.Helper()
	done := make(chan callOutcome, 1)
	go func() {
		var out callOutcome
		defer func() {
			out.panicked = recover()
			done <- out
		}()
		out.ctx, out.err = call()
	}()
	select {
	case out := <-done:
		return out
	case <-time.After(5 * time.Second):
		t.Fatal("interpreter failed to unwind")
		return callOutcome{}
	}
}

// Stop relying on line events once inside spin. Only the opcode checkpoint
// can break the loop. The other goroutine touches just the Go context.
type cancelInLoop struct {
	handle   *rt.DebuggerHandle
	ctx      context.Context
	cancel   context.CancelFunc
	promoted bool
}

func (d *cancelInLoop) OnEvent(th *rt.Thread, _ rt.Cont, _ rt.DebugEvent, line int32) error {
	if line == 4 {
		d.handle.Remove()
		d.promoted = !th.IsMain() && th.HasGoroutine()
		go d.cancel()
		<-d.ctx.Done()
	}
	return nil
}

func TestCallWithContextLoop(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		promoted   bool
	}{
		{"unlimited", "spin()", false},
		{"suspended", "spin()", false},
		{"protected", "xpcall(function() pcall(spin) end, function() handled = true end)", false},
		{"nested", "runtime.callcontext({}, spin)", false},
		{"light", "coroutine.resume(coroutine.create(spin))", false},
		{"promoted", "coroutine.wrap(function() promote(); spin() end)()", true},
		{"pending close", `coroutine.wrap(function()
			local x <close> = setmetatable({}, {__close = function() closed = true; spin() end})
			spin()
		end)()`, true},
		{"error close", `coroutine.resume(coroutine.create(function()
			local x <close> = setmetatable({}, {__close = spin})
			error("close now")
		end))`, true},
		{"explicit close", `local co = coroutine.create(function()
			local x <close> = setmetatable({}, {__close = spin})
			coroutine.yield()
		end)
		coroutine.resume(co)
		coroutine.close(co)`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rt.New(io.Discard)
			cleanup := lib.LoadAll(r)
			r.SetEnvGoFunc(r.GlobalEnv(), "promote", func(_ *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
				return c.Next(), nil
			}, 0, false).SolemnlyDeclareCompliance(rt.ComplyCpuSafe)
			f := loadChunk(t, r, "@spin.lua", strings.TrimSuffix(spinSrc, "outer()\n")+tc.body)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d := &cancelInLoop{ctx: ctx, cancel: cancel}
			d.handle = r.AddDebugger(d, rt.HookFlagLine)
			rec := &traceRecorder{}
			r.AddDebugger(rec, rt.HookFlagAbort)
			def := rt.RuntimeContextDef{HardLimits: rt.RuntimeResources{Cpu: 100000}}
			if tc.name == "unlimited" {
				def = rt.RuntimeContextDef{}
			}
			th := r.MainThread()
			out := boundedCall(t, func() (rt.RuntimeContext, error) {
				return th.CallWithContext(ctx, def, func() error {
					if tc.name == "suspended" {
						defer r.SuspendAccounting()()
					}
					_, err := rt.Call1(th, f)
					return err
				})
			})
			defer r.Close(nil)
			defer cleanup()
			if out.panicked != nil {
				t.Fatalf("unexpected panic: %v", out.panicked)
			}
			checkKilled(t, out.ctx, out.err, context.Canceled)
			if d.promoted != tc.promoted {
				t.Fatalf("promoted = %v, want %v", d.promoted, tc.promoted)
			}
			for _, flag := range []string{"handled", "closed"} {
				if !r.GlobalEnv().Get(rt.StringValue(flag)).IsNil() {
					t.Fatalf("ran Lua during termination: %s", flag)
				}
			}
			_, _, cause, frames := rec.get()
			if !errors.Is(cause, context.Canceled) || len(frames) == 0 ||
				!(strings.HasPrefix(frames[0], "@spin.lua:3 ") || strings.HasPrefix(frames[0], "@spin.lua:4 ")) {
				t.Fatalf("wrong abort cause or PC: %v, %v", cause, frames)
			}
			if (tc.name == "suspended" || tc.name == "unlimited") && out.ctx.UsedResources().Cpu != 0 {
				t.Fatal("cancellation enabled CPU accounting")
			}
			if _, err := runChunk(t, r, "@reuse.lua", "assert(pcall(function() end))"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCallWithContextGoBoundaries(t *testing.T) {
	r := rt.New(io.Discard)
	defer r.Close(nil)
	defer lib.LoadAll(r)()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	r.SetEnvGoFunc(r.GlobalEnv(), "binding", func(th *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
		calls++
		cancel()
		return nil, errors.New("ordinary binding failure")
	}, 0, false)
	f := loadChunk(t, r, "@go.lua", `pcall(binding); retried = true; binding()`)
	th := r.MainThread()
	got, err := th.CallWithContext(ctx, rt.RuntimeContextDef{}, func() error {
		_, err := rt.Call1(th, f)
		return err
	})
	checkKilled(t, got, err, context.Canceled)
	if calls != 1 || !r.GlobalEnv().Get(rt.StringValue("retried")).IsNil() {
		t.Fatal("returned to Lua after cancellation in Go")
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	got, err = th.CallWithContext(ctx, rt.RuntimeContextDef{}, func() error {
		cancel()
		_, err := rt.Call1(th, r.GlobalEnv().Get(rt.StringValue("binding")))
		return err
	})
	checkKilled(t, got, err, context.Canceled)
	if calls != 1 {
		t.Fatal("entered a binding after cancellation")
	}
}

func TestCallWithContextCoroutineExit(t *testing.T) {
	for _, mode := range []string{"success", "cancel", "panic", "close panic", "defer panic", "nested yield", "nested resume"} {
		t.Run(mode, func(t *testing.T) {
			r := rt.New(io.Discard)
			cleanup := lib.LoadAll(r)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var suspended []*rt.Thread
			unwound := 0
			r.SetEnvGoFunc(r.GlobalEnv(), "park", func(th *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
				suspended = append(suspended, th)
				defer func() {
					unwound++
					if mode == "defer panic" && unwound == 1 {
						panic("binding panic")
					}
				}()
				_, err := th.Yield(nil)
				return c.Next(), err
			}, 0, false)
			r.SetEnvGoFunc(r.GlobalEnv(), "boom", func(*rt.Thread, *rt.GoCont) (rt.Cont, error) {
				panic("binding panic")
			}, 0, false)
			src := `for i = 1, 2 do
				local co = coroutine.create(function()
					local x <close> = setmetatable({}, {__close = function() closed = true end})
					park()
				end)
				assert(coroutine.resume(co))
			end
			`
			switch mode {
			case "panic":
				src += `pcall(function() coroutine.resume(coroutine.create(boom)) end)`
			case "close panic":
				src += `coroutine.wrap(function()
					local x <close> = setmetatable({}, {__close = boom})
					error("trigger cleanup")
				end)()`
			case "nested yield":
				src += `local co = coroutine.create(function()
					local c = runtime.callcontext({}, coroutine.yield)
					return true
				end)
				local ok, finished = coroutine.resume(co)
				assert(ok and finished and coroutine.status(co) == "dead")`
			case "nested resume":
				src += `local co = coroutine.create(function()
					local x <close> = setmetatable({}, {__close = function()
						local other = coroutine.create(function()
							local y <close> = setmetatable({}, {__close = function() end})
							return 42
						end)
						local ok, n = coroutine.resume(other)
						nested = ok and n == 42
					end})
					coroutine.yield()
				end)
				assert(coroutine.resume(co))
				assert(coroutine.close(co) and nested)`
			}
			f := loadChunk(t, r, "@park.lua", src)
			th := r.MainThread()
			out := boundedCall(t, func() (rt.RuntimeContext, error) {
				return th.CallWithContext(ctx, rt.RuntimeContextDef{}, func() error {
					_, err := rt.Call1(th, f)
					if mode == "cancel" {
						cancel()
					}
					return err
				})
			})
			defer r.Close(nil)
			defer cleanup()
			switch mode {
			case "panic", "close panic", "defer panic":
				if out.panicked != "binding panic" {
					t.Fatalf("wanted original panic, got %+v", out)
				}
			case "cancel":
				checkKilled(t, out.ctx, out.err, context.Canceled)
			default:
				if out.panicked != nil || out.err != nil || out.ctx.Status() != rt.StatusDone {
					t.Fatalf("call failed: %+v", out)
				}
			}
			if unwound != 2 || len(suspended) != 2 || !r.GlobalEnv().Get(rt.StringValue("closed")).IsNil() {
				t.Fatalf("parked %d, unwound %d, or executed a discarded Lua close", len(suspended), unwound)
			}
			for _, co := range suspended {
				if co.Status() != rt.ThreadDead {
					t.Fatalf("suspended coroutine survived: %v", co.Status())
				}
			}
			if _, err := runChunk(t, r, "@reuse.lua", `assert(coroutine.wrap(function() return true end)())`); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type cancellationResource struct {
	release func()
}

func (r *cancellationResource) ReleaseResources(*rt.UserData) { r.release() }

func TestCallWithContextFinalizers(t *testing.T) {
	for _, mode := range []string{"cancel before close", "cancel in gc", "cancel in release", "cancel after error", "panic in release"} {
		t.Run(mode, func(t *testing.T) {
			r := rt.New(io.Discard)
			cleanup := lib.LoadAll(r)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			released, finalized := 0, 0
			r.SetEnvGoFunc(r.GlobalEnv(), "finalize", func(_ *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
				finalized++
				if mode == "cancel in gc" {
					cancel()
				}
				return c.Next(), nil
			}, 0, false)
			f := loadChunk(t, r, "@gc.lua", `local mt = {__gc = function()
				local x <close> = setmetatable({}, {__close = function() closed = true end})
				pcall(finalize)
			end}
			first = setmetatable({}, mt)
			second = setmetatable({}, mt)`)
			out := boundedCall(t, func() (rt.RuntimeContext, error) {
				return r.MainThread().CallWithContext(ctx, rt.RuntimeContextDef{GCPolicy: rt.ShareGCPolicy}, func() error {
					for i := 0; i < 2; i++ {
						v := r.NewUserDataValue(&cancellationResource{release: func() {
							released++
							if mode == "cancel in release" || mode == "cancel after error" {
								cancel()
							}
							if mode == "panic in release" && released == 1 {
								panic("release")
							}
						}}, nil)
						r.SetTable(r.GlobalEnv(), rt.IntValue(int64(i)), v)
					}
					_, err := rt.Call1(r.MainThread(), f)
					if mode == "cancel before close" {
						cancel()
					}
					if mode == "cancel after error" && err == nil {
						return errors.New("ordinary failure")
					}
					return err
				})
			})
			want := 2
			switch mode {
			case "cancel before close":
				want = 0
			case "cancel in gc":
				want = 1
			}
			if mode == "panic in release" {
				if out.panicked != "release" {
					t.Fatalf("missing releaser panic: %+v", out)
				}
			} else {
				checkKilled(t, out.ctx, out.err, context.Canceled)
			}
			if finalized != want || released != 2 || (want < 2 && !r.GlobalEnv().Get(rt.StringValue("closed")).IsNil()) {
				t.Fatalf("finalized %d (want %d), released %d, or executed a discarded close", finalized, want, released)
			}
			if _, err := runChunk(t, r, "@reuse.lua", "assert(true)"); err != nil {
				t.Fatal(err)
			}
			cleanup()
			r.Close(nil)
			if finalized != want || released != 2 {
				t.Fatalf("parent ran child finalizers: %d, releases: %d", finalized, released)
			}
		})
	}
}
