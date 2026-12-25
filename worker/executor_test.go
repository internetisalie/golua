//go:build !noquotas

package worker

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	rt "github.com/internetisalie/golua/runtime"
)

func testExecutor(t *testing.T, cfg Config) *Executor {
	t.Helper()
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func expectRunError(t *testing.T, e *Executor, ctx context.Context, c Call, want error) {
	t.Helper()
	v, err := e.Run(ctx, c)
	if v != nil || !errors.Is(err, want) {
		t.Fatalf("got (%v, %v), want (nil, %v)", v, err, want)
	}
	var lua *rt.Error
	var syntax *rt.SyntaxError
	if errors.As(err, &lua) || errors.As(err, &syntax) {
		t.Fatalf("runtime error escaped: %T", err)
	}
}

func TestExecutorConfig(t *testing.T) {
	e := testExecutor(t, Config{})
	limits := TransferLimits{Bytes: 65536, Depth: 32}
	if e.cfg.CPU != 2_000_000 || e.cfg.Memory != 16<<20 || e.cfg.Timeout != 15*time.Second ||
		e.cfg.MaxSource != 65536 || e.cfg.Input != limits || e.cfg.Output != limits {
		t.Fatalf("unexpected defaults: %+v", e.cfg)
	}
	for _, cfg := range []Config{
		{Timeout: -1}, {MaxSource: -1},
		{Input: TransferLimits{Bytes: -1}}, {Output: TransferLimits{Bytes: -1}},
		{Input: TransferLimits{Depth: -1}}, {Output: TransferLimits{Depth: -1}},
		{Input: TransferLimits{Depth: 1025}},
	} {
		if e, err := New(cfg); e != nil || !errors.Is(err, ErrConfig) {
			t.Fatalf("New(%+v) = (%v, %v)", cfg, e, err)
		}
	}
	expectRunError(t, new(Executor), t.Context(), Call{}, ErrConfig)
}

func TestExecutorModule(t *testing.T) {
	e := testExecutor(t, Config{})
	for src, want := range map[string]any{
		`return function(x) return x, function() end end, false`: int64(42),
		`return function() end`:                                  nil,
		`return function() return _G == nil and require == nil and package == nil
			and io == nil and os == nil and load == nil and loadfile == nil
			and debug == nil and coroutine == nil and print == nil end`: true,
	} {
		v, err := e.Run(t.Context(), Call{Source: []byte(src), Input: int64(42)})
		if err != nil || v != want {
			t.Errorf("%s: got (%v, %v), want %v", src, v, err, want)
		}
	}
	for src, want := range map[string]error{
		`return (`: ErrCompile, `goto missing`: ErrCompile,
		`return 7`: ErrLua, `return`: ErrLua, `missing()`: ErrLua,
		`return function() missing() end`:         ErrLua,
		`while true do end`:                       ErrQuota,
		`return function() while true do end end`: ErrQuota,
	} {
		t.Run(src, func(t *testing.T) {
			expectRunError(t, e, t.Context(), Call{Source: []byte(src)}, want)
		})
	}
	var binary bytes.Buffer
	if _, err := rt.MarshalConst(&binary, rt.IntValue(1), 1024); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"", "\xef\xbb\xbf#!/usr/bin/lua\n"} {
		expectRunError(t, e, t.Context(), Call{Source: append([]byte(prefix), binary.Bytes()...)}, ErrCompile)
	}
}

func TestExecutorQuotaPhases(t *testing.T) {
	c := Call{Source: []byte("return function(x) return x end")}
	for _, cfg := range []Config{
		{CPU: 1}, {Memory: 1},
		{Memory: 50, Install: func(_ context.Context, r *rt.Runtime) error {
			r.RequireBytes(51)
			return nil
		}},
	} {
		expectRunError(t, testExecutor(t, cfg), t.Context(), c, ErrQuota)
	}
	// Input bytes also count against runtime memory after preparation.
	c.Input = map[string]any{strings.Repeat("k", 32000): true}
	expectRunError(t, testExecutor(t, Config{Memory: 16000}), t.Context(), c, ErrQuota)
}

func TestExecutorCancellation(t *testing.T) {
	const source = `return function() wait(); again(); return true end`
	c := Call{Source: []byte(source)}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	calls := 0
	e := testExecutor(t, Config{Install: func(exec context.Context, r *rt.Runtime) error {
		calls++
		const safe = rt.ComplyCpuSafe | rt.ComplyMemSafe | rt.ComplyTimeSafe | rt.ComplyIoSafe
		if r.FSAccess().IsUnrestricted() || r.GCPolicy() != rt.IsolateGCPolicy || r.RequiredFlags() != safe {
			t.Error("installer outside restricted context")
		}
		rt.SolemnlyDeclareCompliance(safe,
			r.SetEnvGoFunc(r.GlobalEnv(), "wait", func(_ *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
				cancel(ErrTimeout)
				<-exec.Done()
				return c.Next(), nil
			}, 0, false),
			r.SetEnvGoFunc(r.GlobalEnv(), "again", func(_ *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
				t.Error("called another binding after cancellation")
				return c.Next(), nil
			}, 0, false))
		return nil
	}})
	expectRunError(t, e, ctx, c, context.Canceled)
	expectRunError(t, e, ctx, c, context.Canceled)
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	expectRunError(t, e, expired, c, context.DeadlineExceeded)
	if calls != 1 {
		t.Fatalf("Install called %d times", calls)
	}
}

func TestExecutorDeadlineSources(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := testExecutor(t, Config{Timeout: time.Second, Install: func(ctx context.Context, _ *rt.Runtime) error {
			<-ctx.Done()
			return ctx.Err()
		}})
		parent, cancel := context.WithTimeoutCause(context.Background(), time.Millisecond, ErrTimeout)
		defer cancel()
		expectRunError(t, e, parent, Call{}, context.DeadlineExceeded)
		expectRunError(t, e, context.Background(), Call{}, ErrTimeout)
	})
}

func TestExecutorRejectsUndeclaredBinding(t *testing.T) {
	e := testExecutor(t, Config{Install: func(_ context.Context, r *rt.Runtime) error {
		r.SetEnvGoFunc(r.GlobalEnv(), "unsafe", func(_ *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
			t.Error("ran undeclared binding")
			return c.Next(), nil
		}, 0, false)
		return nil
	}})
	expectRunError(t, e, t.Context(), Call{Source: []byte(`return function() unsafe() end`)}, ErrLua)
}

type executorResource struct{ release func() }

func (r *executorResource) ReleaseResources(*rt.UserData) { r.release() }

func TestExecutorTeardown(t *testing.T) {
	c := Call{Source: []byte(`return function() service(); return true end`)}
	for _, tc := range []struct {
		mode string
		want error
	}{
		{"install error", ErrHost}, {"install panic", ErrHost}, {"binding panic", ErrHost},
		{"quota then cancel", ErrQuota}, {"cancel during release", context.Canceled},
		{"release panic", ErrHost},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			releases := 0
			mode := tc.mode
			e := testExecutor(t, Config{Install: func(_ context.Context, r *rt.Runtime) error {
				resource := &executorResource{release: func() {
					releases++
					switch mode {
					case "cancel during release", "quota then cancel":
						cancel()
					case "release panic":
						panic("release")
					}
				}}
				r.SetEnv(r.GlobalEnv(), "resource", r.NewUserDataValue(resource, nil))
				switch mode {
				case "install error":
					return errors.New("setup")
				case "install panic":
					panic("setup")
				case "quota then cancel":
					r.RequireCPU(2_000_000)
				}
				f := r.SetEnvGoFunc(r.GlobalEnv(), "service", func(_ *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
					if mode == "binding panic" {
						panic("binding")
					}
					return c.Next(), nil
				}, 0, false)
				f.SolemnlyDeclareCompliance(r.RequiredFlags())
				return nil
			}})
			expectRunError(t, e, ctx, c, tc.want)
			if releases != 1 {
				t.Fatalf("released %d times before Run returned", releases)
			}
			mode = "success"
			v, err := e.Run(t.Context(), c)
			if err != nil || v != true || releases != 2 {
				t.Fatalf("next call: %v, %v, releases=%d", v, err, releases)
			}
		})
	}
}

func TestExecutorDetachedError(t *testing.T) {
	cause := errors.New(strings.Repeat("\xff", 4096))
	e := testExecutor(t, Config{Install: func(_ context.Context, r *rt.Runtime) error {
		f := r.SetEnvGoFunc(r.GlobalEnv(), "fail", func(_ *rt.Thread, _ *rt.GoCont) (rt.Cont, error) {
			return nil, cause
		}, 0, false)
		f.SolemnlyDeclareCompliance(r.RequiredFlags())
		return nil
	}})
	_, err := e.Run(t.Context(), Call{Source: []byte("return function() fail() end")})
	var lua *rt.Error
	if !errors.Is(err, ErrLua) || errors.Is(err, cause) || errors.As(err, &lua) ||
		len(err.Error()) > 1024 || !utf8.ValidString(err.Error()) {
		t.Fatalf("expected a detached, bounded diagnostic: %v", err)
	}
}

func TestExecutorConcurrentIsolation(t *testing.T) {
	e := testExecutor(t, Config{})
	var wg sync.WaitGroup
	for i := range int64(8) {
		wg.Go(func() {
			c := Call{Source: []byte(`return function(x)
				if seen then return false end
				seen = true
				return x
			end`), Input: i}
			if v, err := e.Run(t.Context(), c); err != nil || v != i {
				t.Errorf("input %d: %v, %v", i, v, err)
			}
		})
	}
	wg.Wait()
}
