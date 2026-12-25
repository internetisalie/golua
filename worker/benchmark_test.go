//go:build !noquotas

package worker

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	rt "github.com/internetisalie/golua/runtime"
)

func BenchmarkInterpreterTightLoop(b *testing.B) {
	r := rt.New(io.Discard)
	defer r.Close(nil)
	src := []byte(`local s = 0; for i = 1, 100000 do s = s + i end; return s`)
	chunk, err := r.CompileAndLoadLuaChunk("loop", src, rt.TableValue(r.GlobalEnv()))
	if err != nil {
		b.Fatal(err)
	}
	th := r.MainThread()
	run := func() error {
		_, err := rt.Call1(th, rt.FunctionValue(chunk))
		return err
	}
	// Match CallWithContext's GC policy. Measure both an otherwise untracked
	// embedder and a worker that already pays for CPU and memory accounting.
	def := rt.RuntimeContextDef{GCPolicy: rt.IsolateGCPolicy}
	ordinary := func(b *testing.B) {
		for b.Loop() {
			if _, err := th.CallContext(def, run); err != nil {
				b.Fatal(err)
			}
		}
	}
	cancellable := func(b *testing.B) {
		ctx := b.Context()
		for b.Loop() {
			if _, err := th.CallWithContext(ctx, def, run); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("Unlimited/Disabled", ordinary)
	b.Run("Unlimited/Enabled", cancellable)
	def.HardLimits = rt.RuntimeResources{Cpu: 2_000_000, Memory: 16 << 20}
	b.Run("Budgeted/Disabled", ordinary)
	b.Run("Budgeted/Enabled", cancellable)
}

func BenchmarkWorker(b *testing.B) {
	e, err := New(Config{})
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name, input string
	}{
		{"Startup", ""},
		{"RoundTrip32KiB", strings.Repeat("x", 32<<10)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := b.Context()
			call := Call{Source: []byte(echoModule), Input: tc.input}
			b.ReportAllocs()
			b.SetBytes(int64(len(tc.input)))
			for b.Loop() {
				if _, err := e.Run(ctx, call); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Detach inside the loop so only the interpreter's checkpoints can stop it.
type loopHandshake struct {
	handle  *rt.DebuggerHandle
	entered chan struct{}
}

func (h *loopHandshake) OnEvent(_ *rt.Thread, _ rt.Cont, _ rt.DebugEvent, line int32) error {
	if line == 4 {
		h.handle.Remove()
		close(h.entered)
	}
	return nil
}

func BenchmarkWorkerLuaCancelLatency(b *testing.B) {
	call := Call{Source: []byte(`return function()
		local i = 0
		while true do
			i = i + 1
		end
	end`)}
	b.StopTimer()
	b.ResetTimer()
	for range b.N {
		h := &loopHandshake{entered: make(chan struct{})}
		e, err := New(Config{CPU: 100_000_000, Install: func(_ context.Context, r *rt.Runtime) error {
			h.handle = r.AddDebugger(h, rt.HookFlagLine)
			return nil
		}})
		if err != nil {
			b.Fatal(err)
		}
		ctx, cancel := context.WithCancel(b.Context())
		done := make(chan error, 1)
		go func() {
			_, err := e.Run(ctx, call)
			done <- err
		}()
		select {
		case <-h.entered:
		case err := <-done:
			cancel()
			b.Fatalf("worker exited before entering the loop: %v", err)
		}
		b.StartTimer()
		cancel()
		err = <-done
		b.StopTimer()
		if !errors.Is(err, context.Canceled) {
			b.Fatalf("expected cancellation, got %v", err)
		}
	}
}
