// Package worker runs text Lua modules in fresh runtimes with bounded data
// transfer. The host controls concurrency and supplies all permitted bindings.
// The default environment is empty, including the absence of base libraries.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	rt "github.com/internetisalie/golua/runtime"
)

// Run errors can be inspected with errors.Is. Caller cancellation and
// deadlines use context.Canceled and context.DeadlineExceeded directly.
var (
	ErrConfig  = errors.New("worker: invalid configuration")
	ErrInput   = errors.New("worker: invalid input")
	ErrOutput  = errors.New("worker: invalid output")
	ErrCompile = errors.New("worker: compilation failed")
	ErrLua     = errors.New("worker: Lua execution failed")
	ErrQuota   = errors.New("worker: resource quota exhausted")
	ErrTimeout = errors.New("worker: execution timed out")
	ErrHost    = errors.New("worker: host failure")
)

// A private cause distinguishes our timer even if the caller uses ErrTimeout
// as its own cancellation cause.
var executionTimeout = errors.New("worker execution deadline")

const (
	maxMetadata = 1024
	maxError    = 1024
)

// Call describes one invocation. ID is for the host and Name is for compiler
// diagnostics; each is limited to 1024 bytes. Source is text, never bytecode.
type Call struct {
	ID, Name string
	Source   []byte
	Input    Value
}

// Config zero fields use finite defaults: 2 million CPU units, 16 MiB of
// runtime memory, 15 seconds, 64 KiB of source and the TransferLimits defaults.
// CPU and memory are interpreter accounting units, not process limits.
type Config struct {
	CPU, Memory   uint64
	Timeout       time.Duration
	MaxSource     int
	Input, Output TransferLimits

	// Install is trusted Go code, called once per runtime inside its execution
	// context. It may run concurrently for different calls. Freeze service
	// selection before use, reauthorize at each service call, honor ctx, and
	// account for work and allocations. Go functions require ComplyCpuSafe,
	// ComplyMemSafe, ComplyTimeSafe and ComplyIoSafe. These declarations are
	// promises by the host; the runtime cannot enforce them inside Go code.
	//
	// Do not retain runtime objects, expose coroutine creation, or access the
	// runtime from another goroutine. Release host resources on all exits,
	// including partial setup, independently of Lua cleanup. Resource
	// releasers must not panic. Do not call runtime.Goexit: synchronous Run
	// executes on the caller's goroutine. Only install functions safe for the plugin.
	Install func(context.Context, *rt.Runtime) error
}

// Executor can be used concurrently. Construct it with New.
type Executor struct {
	cfg Config
}

// New validates configuration without running Install. Builds with noquotas
// return runtime.ErrContextUnsupported.
func New(cfg Config) (*Executor, error) {
	if !rt.QuotasAvailable {
		return nil, rt.ErrContextUnsupported
	}
	if cfg.Timeout < 0 || cfg.MaxSource < 0 {
		return nil, ErrConfig
	}
	if cfg.CPU == 0 {
		cfg.CPU = 2_000_000
	}
	if cfg.Memory == 0 {
		cfg.Memory = 16 << 20
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.MaxSource == 0 {
		cfg.MaxSource = 64 << 10
	}
	for _, limits := range []*TransferLimits{&cfg.Input, &cfg.Output} {
		if limits.Bytes < 0 || limits.Depth < 0 || limits.Depth > maxDepth {
			return nil, ErrConfig
		}
		if limits.Bytes == 0 {
			limits.Bytes = 64 << 10
		}
		if limits.Depth == 0 {
			limits.Depth = 32
		}
	}
	return &Executor{cfg: cfg}, nil
}

func (e *Executor) check(ctx context.Context) error {
	if !rt.QuotasAvailable {
		return rt.ErrContextUnsupported
	}
	if e == nil || e.cfg.CPU == 0 {
		return ErrConfig
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInput)
	}
	return ctx.Err()
}

// Run copies the call and executes its chunk with no arguments. The chunk's
// first result must be a function. It receives exactly one argument, even
// for nil input. Only its first result is copied; no results means nil.
// Do not mutate the call during Run.
//
// Timeout starts after preparation. Cancellation is cooperative: compilation
// and Go bindings can delay it. Run always waits for runtime teardown.
func (e *Executor) Run(ctx context.Context, c Call) (Value, error) {
	frozen, err := e.prepare(ctx, c)
	if err != nil {
		return nil, err
	}
	return e.runPrepared(ctx, frozen)
}

func (e *Executor) runPrepared(parent context.Context, c Call) (value Value, err error) {
	if err := e.check(parent); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeoutCause(parent, e.cfg.Timeout, executionTimeout)
	defer cancel()
	defer func() {
		if recover() != nil {
			// Never format the panic value: it may contain runtime objects
			// or have a String method that calls back into the host.
			value, err = nil, ErrHost
		}
	}()
	r := rt.New(io.Discard)
	defer func() {
		// A directly deferred Runtime.Close recovers and immediately
		// re-panics a host panic before setting up its own cleanup.
		var closeErr error
		r.Close(&closeErr)
		if err == nil {
			if closeErr != nil {
				value, err = nil, ErrHost
			} else if failure := executionError(ctx); failure != nil {
				value, err = nil, failure
			}
		}
	}()
	r.SetWarner(nil)
	// Use a single deadline. A separate Millis quota would race the timer
	// and make the same timeout appear as either a quota or a deadline.
	def := rt.RuntimeContextDef{
		HardLimits:    rt.RuntimeResources{Cpu: e.cfg.CPU, Memory: e.cfg.Memory},
		RequiredFlags: rt.ComplyTimeSafe | rt.ComplyIoSafe,
		GCPolicy:      rt.IsolateGCPolicy,
	}
	t := r.MainThread()
	phase := ErrHost
	state, err := t.CallWithContext(ctx, def, func() error {
		if e.cfg.Install != nil {
			if err := e.cfg.Install(ctx, r); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		phase = ErrCompile
		chunk, err := r.LoadFromSourceOrCode(c.Name, c.Source, "t", rt.TableValue(r.GlobalEnv()), true)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		phase = ErrLua
		entry, err := callModule(t, rt.FunctionValue(chunk))
		if err != nil {
			return err
		}
		if _, ok := entry.TryCallable(); !ok {
			return errors.New("module must return a function")
		}
		input, err := pushInput(ctx, r, c.Input)
		if err != nil {
			return err
		}
		result, err := callModule(t, entry, input)
		if err != nil {
			return err
		}
		phase = ErrOutput
		b := budget{left: e.cfg.Output.Bytes, kind: ErrOutput}
		value, err = b.copyOutput(ctx, r, result, e.cfg.Output.Depth, make(map[*rt.Table]bool))
		if err == nil {
			phase = ErrLua // pending Lua cleanup can still fail
		}
		return err
	})
	if term, ok := err.(rt.ContextTerminationError); ok && state.Status() == rt.StatusKilled {
		// Preserve a quota already raised, even if cancellation arrived
		// during cleanup. Only runtime termination can identify a quota.
		if !errors.Is(term, context.Canceled) && !errors.Is(term, context.DeadlineExceeded) {
			return nil, diagnostic(ErrQuota, term)
		}
	}
	if failure := executionError(ctx); failure != nil {
		return nil, failure
	}
	if err != nil {
		return nil, diagnostic(phase, err)
	}
	return value, nil
}

// Loading the module and invoking its entry point are separate top-level
// calls. Neither traceback should inherit frames from an earlier call.
func callModule(t *rt.Thread, fn rt.Value, args ...rt.Value) (rt.Value, error) {
	result := rt.NewTerminationWith(nil, 1, false)
	if err := rt.Call(t, fn, args, result); err != nil {
		return rt.NilValue, err
	}
	return result.Get(0), nil
}

func executionError(ctx context.Context) error {
	err := ctx.Err()
	if err == context.DeadlineExceeded && context.Cause(ctx) == executionTimeout {
		return ErrTimeout
	}
	return err
}

// Keep only a bounded copy of diagnostic text. In particular, *rt.Error
// holds a Lua value and can wrap an arbitrary Go error. Never let either
// cross the runtime boundary, or invoke a metamethod to format an error.
func diagnostic(kind, err error) error {
	var message string
	if lua, ok := err.(*rt.Error); ok {
		message, _ = lua.Value().TryString()
	} else {
		message = err.Error()
	}
	message = strings.TrimPrefix(message, kind.Error()+": ")
	if message == "" {
		return kind
	}
	limit := maxError - len(kind.Error()) - 2
	message = strings.ToValidUTF8(message[:min(len(message), limit)], "?")
	return fmt.Errorf("%w: %s", kind, message)
}
