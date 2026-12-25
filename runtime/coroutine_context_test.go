//go:build !noquotas

package runtime

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"unsafe"
)

func TestCoroutineContextResumeBudget(t *testing.T) {
	t.Run("cancellable", func(t *testing.T) { checkResumeBudget(t, true) })
	t.Run("ordinary", func(t *testing.T) { checkResumeBudget(t, false) })
}

func checkResumeBudget(t *testing.T, cancellable bool) {
	for _, promoted := range []bool{false, true} {
		for _, outerLimit := range []uint64{0, 1 << 20} {
			// An empty child catches underflow; an existing charge catches a
			// silent refund that happens to fit in the child's budget.
			for _, existing := range []uint64{0, 4096} {
				name := fmt.Sprintf("promoted=%t/outer=%d/existing=%d", promoted, outerLimit, existing)
				t.Run(name, func(t *testing.T) {
					r := New(io.Discard)
					defer r.Close(nil)
					main := r.MainThread()
					co := NewThread(r)
					var opts []GoFunctionOption
					if !promoted {
						opts = append(opts, NoYieldAcross)
					}
					step := r.SetEnvGoFunc(r.GlobalEnv(), "step", func(th *Thread, c *GoCont) (Cont, error) {
						if !promoted {
							return th.YieldFrom(c)
						}
						_, err := th.Yield(nil)
						return c.Next(), err
					}, 1, true, opts...)
					step.SolemnlyDeclareCompliance(ComplyMemSafe)
					// Keep both a Lua frame and a Go frame with fixed and
					// variadic arguments alive over the yield.
					body, err := r.CompileAndLoadLuaChunk("resume", []byte(`step(1, 2, 3)`), TableValue(r.GlobalEnv()))
					if err != nil {
						t.Fatal(err)
					}
					co.Start(body)
					def := RuntimeContextDef{HardLimits: RuntimeResources{Memory: outerLimit}}
					call := main.CallContext
					if cancellable {
						call = func(def RuntimeContextDef, f func() error) (RuntimeContext, error) {
							return main.CallWithContext(context.Background(), def, f)
						}
					}
					outer, err := call(def, func() error {
						if _, err := co.Resume(main, nil); err != nil {
							return err
						}
						if co.Status() != ThreadSuspended || co.HasGoroutine() != promoted {
							t.Fatalf("first resume: status=%v promoted=%v", co.Status(), co.HasGoroutine())
						}
						child, err := main.CallContext(RuntimeContextDef{HardLimits: RuntimeResources{Memory: 1 << 16}}, func() error {
							r.RequireMem(existing)
							_, err := co.Resume(main, nil)
							return err
						})
						if err != nil {
							return err
						}
						if got := child.UsedResources().Memory; got != existing {
							t.Fatalf("child used %d bytes, want %d", got, existing)
						}
						return nil
					})
					if err != nil || co.Status() != ThreadDead {
						t.Fatalf("second resume: status=%v err=%v", co.Status(), err)
					}
					if outerLimit != 0 {
						want := existing
						if promoted {
							// The two threads retain their channels, but the
							// goroutine's stack and both frames are gone.
							want += 2 * resumeChannelSize
						}
						if got := outer.UsedResources().Memory; got != want {
							t.Fatalf("outer used %d bytes, want %d", got, want)
						}
					}
				})
			}
		}
	}
}

func TestCoroutineContextRawPushBlocksYield(t *testing.T) {
	for _, promoted := range []bool{false, true} {
		for _, isolated := range []bool{false, true} {
			t.Run(fmt.Sprintf("promoted=%t/isolated=%t", promoted, isolated), func(t *testing.T) {
				r := New(io.Discard)
				defer r.Close(nil)
				main := r.MainThread()
				co := NewThread(r)
				var opts []GoFunctionOption
				if !promoted {
					opts = append(opts, NoYieldAcross)
				}
				var yieldErr error
				var yieldable bool
				var childDir string
				body := NewGoFunction(func(th *Thread, c *GoCont) (Cont, error) {
					limits := RuntimeResources{Cpu: 1000}
					if isolated {
						defer th.PushIsolatedEvalContext(limits)()
					} else {
						th.PushContext(RuntimeContextDef{WorkDir: "child", HardLimits: limits})
						defer th.PopContext()
					}
					childDir = th.WorkDir()
					th.RequireCPU(17)
					yieldable = th.IsYieldable()
					if promoted {
						_, yieldErr = th.Yield(nil)
					} else {
						_, yieldErr = th.YieldFrom(c)
					}
					if yieldErr != errYieldAcrossGo {
						return nil, yieldErr
					}
					return c.Next(), nil
				}, "push", 0, false, opts...)
				body.SolemnlyDeclareCompliance(ComplyCpuSafe)
				co.Start(body)
				def := RuntimeContextDef{WorkDir: "outer", HardLimits: RuntimeResources{Cpu: 10000}}
				outer, err := main.CallWithContext(context.Background(), def, func() error {
					dir := r.WorkDir()
					_, err := co.Resume(main, nil)
					if err != nil {
						return err
					}
					wantChild := dir
					if !isolated {
						wantChild = filepath.Join(dir, "child")
					}
					if yieldErr != errYieldAcrossGo || yieldable || co.Status() != ThreadDead ||
						childDir != wantChild || r.WorkDir() != dir {
						t.Fatalf("yield=%v yieldable=%v status=%v child=%q resumer=%q", yieldErr, yieldable, co.Status(), childDir, r.WorkDir())
					}
					r.RequireCPU(3)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				want := uint64(1 + 3) // Go binding and resumer
				if !isolated {
					want += 17
				}
				if got := outer.UsedResources().Cpu; got != want {
					t.Fatalf("outer CPU = %d, want %d", got, want)
				}
			})
		}
	}
}

func TestCoroutineContextFirstResumeFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit uint64
	}{
		{"allocation", 1},
		{"argument", uint64(unsafe.Sizeof(GoCont{})) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New(io.Discard)
			defer r.Close(nil)
			co := NewThread(r)
			body := NewGoFunction(func(*Thread, *GoCont) (Cont, error) {
				t.Fatal("ran a partially initialized coroutine")
				return nil, nil
			}, "body", 0, true, NoYieldAcross)
			body.SolemnlyDeclareCompliance(ComplyMemSafe)
			co.Start(body)
			main := r.MainThread()
			def := RuntimeContextDef{HardLimits: RuntimeResources{Memory: tc.limit}}
			ctx, err := main.CallWithContext(context.Background(), def, func() error {
				_, err := co.Resume(main, []Value{IntValue(1)})
				return err
			})
			if _, ok := err.(ContextTerminationError); !ok || ctx.Status() != StatusKilled {
				t.Fatalf("first resume: status=%v err=%v", ctx.Status(), err)
			}
			want := unsafe.Sizeof(GoCont{})
			if tc.name == "argument" {
				want += unsafe.Sizeof(Value{})
			}
			if got := ctx.UsedResources().Memory; got != uint64(want) {
				t.Fatalf("failed at the wrong allocation: charged %d bytes, want %d", got, want)
			}
			if co.Status() != ThreadDead || co.caller != nil || co.resumeContext != nil {
				t.Fatalf("failed start left status=%v caller=%p context=%p", co.Status(), co.caller, co.resumeContext)
			}
			if _, err := co.Resume(main, nil); err == nil {
				t.Fatal("resumed a coroutine whose first call failed")
			}
		})
	}
}
