# Cancellable Lua workers for plugin hosts

Use `Thread.CallWithContext` to interrupt Lua in an existing runtime.
Use [`worker`](../worker) to run a text module in a fresh runtime with
bounded input and output. `Executor.Run` waits for a single invocation;
`Executor.Queue` runs calls serially and wakes the host when results are
ready. See the [runnable examples](../worker/example_test.go). The host
owns its services, callbacks and event loop. The Agent and Desktop examples
below describe how a host can integrate these APIs.

## Start with an agent tool call

Consider a `loom-agent` plugin that reads a report and ranks its rows.
The agent can stop the turn while the plugin is reading, while it is
ranking, or after it finishes but before the agent accepts the result.

```text
  Agent: resolve plugin, bind permitted services, reserve tool budget
       │
       ├── host scheduler ──► Run(ctx, call) ──────────► fresh Lua runtime
       │                                                        │
       ├── cancel() ──► execution context ──────┬──► Go service call
       │                                       └──► Lua execution checkpoint
       │
       └── claim result ◄── Run returns a copied outcome after runtime closes
                    │
                    └── record tool outcome and resume the turn if still current
```

The agent's component registry selects the plugin version and binds a
report reader for this workspace and invocation. The plugin receives the
reader through a small host module. It has no access to the registry itself.

```lua
-- The host supplies reports. The plugin defines rank in Lua.
return function(input)
    local rows, err = reports.read(input.report)
    if err then error(err.message) end
    return rank(rows)
end
```

If `reports.read` uses Go's HTTP client, passing the execution context to
the request lets cancellation interrupt the request or a response body
read. An ordinary read error returns to Lua. For a cancelled invocation
the interpreter stops at the return from Go, before the plugin can retry
or start ranking. If `rank` is already running a pure Lua loop, the
interpreter observes the same signal during execution. Plugin authors
need no cancellation checks in Lua.

## Interpreter support

`Thread.CallContext` and `RuntimeContextDef` remain available unchanged.
For cancellation, pass a non-nil Go context to the additional method:

```go
func (t *Thread) CallWithContext(
    ctx context.Context, def RuntimeContextDef, f func() error,
) (RuntimeContext, error)
```

The caller may invoke a Go cancel function from any goroutine. Only the
thread executing Lua touches the runtime. Calling `SetStopLevel(HardStop)`
on a different goroutine would mutate live interpreter state and could
raise the termination panic on the caller's stack.

- The runtime rejects an already cancelled context before invoking `f`.
  It checks again before entering and after returning from a Go binding,
  on resumption and during teardown, even after an ordinary error.
- The opcode checkpoint used for [quotas](../quotas.md) checks the signal
  every 10,000 instructions. The countdown is independent of quotas and
  continues without limits, while accounting is suspended and across nested
  calls. A debugger sees the interrupted instruction.
- Nested calls inherit the outer cancellation signal. A child can add an
  earlier deadline. Entry and exit checks keep repeated short calls from
  postponing cancellation. A cancelled parent unwinds to its own boundary
  even if an inner call catches a quota termination. A child-only
  cancellation leaves its parent usable.
- The executing thread terminates with `StatusKilled`. The value
  `ContextTerminationError` unwraps to `ctx.Err()` so `errors.Is` can
  distinguish `context.Canceled` and `context.DeadlineExceeded` from a
  resource limit. A quota failure already raised takes precedence. A Lua `pcall`,
  `xpcall` or coroutine resume cannot turn cancellation into success.
- Each call isolates finalizers and restores parent accounting on exit.
  Termination discards pending Lua close handlers and remaining Lua
  finalizers. Host resources need Go cleanup independent of Lua.
  A paused debugger must observe the signal or resume before execution
  can unwind. Changing a userdata metatable in an isolated child keeps Go
  resource cleanup in the pool that first registered it.
- In a `noquotas` build, `worker.New` and `CallWithContext` return
  `runtime.ErrContextUnsupported` before running plugin code. The call
  takes ownership of `def.FSAccess` even on rejection or pre-cancellation.

An arbitrary Go function can still block. Each binding must pass the
context to its dependencies and check it during long computations.
Bound source loading, compilation and data conversion separately and
check cancellation between phases. Do not promise a wall-clock bound for
code that never reaches a checkpoint. A host requiring forced termination
of such code needs a separate process.

During cancellable execution a coroutine cannot yield across a runtime
context it pushed: the resumer would inherit the suspended context. Both
coroutine engines forward termination and host panics to the resumer. A
`CallWithContext` owns the goroutine stacks started in its scope. It
unwinds suspended stacks at exit, even after success, running Go defers
and skipping Lua cleanup. Keep such coroutines within the call. The worker
environment omits the coroutine library.

## Worker contract

The `worker` package imports the runtime. The runtime has no
dependency on queues, plugins or host frameworks. A host with its own
bounded scheduler can call `Run` directly. An event-driven host can use a serial queue built on
the same executor. The host limits total concurrency across instances.

```go
func New(cfg Config) (*Executor, error)
func (e *Executor) Run(ctx context.Context, call Call) (Value, error)
func (e *Executor) Queue(capacity int) (*Queue, error)
func (q *Queue) Submit(ctx context.Context, call Call) (*Job, error)
func (j *Job) Cancel()
func (j *Job) ID() string
func (q *Queue) Ready() <-chan struct{}
func (q *Queue) Next() (Outcome, bool)
func (q *Queue) Close()
func (q *Queue) Wait(ctx context.Context) error
```

Zero fields in `Config` select finite defaults: 2,000,000 CPU units, 16 MiB
of runtime memory accounting, 15 seconds of execution time, 64 KiB of
source, and separate 64 KiB input and output budgets with a nesting depth
of 32. The memory figure is interpreter accounting; Go allocations and
compiler working memory can exceed it. `Install(ctx, r)` runs inside the
execution budget. The environment starts empty, even of base functions.
Install only the bindings each plugin needs. Each Go function must declare
CPU, memory, time and I/O compliance. These are promises by trusted code.
Bound service responses before buffering and propagate `ctx` to services.

`Call` carries an opaque host ID and a diagnostic name (each up to 1,024
bytes), bounded Lua source and plain input. The host resolves the source
and freezes the binding selection before submission. Authorize each
service call at use time so
revocation takes effect during execution. No ambient filesystem, network,
package search path or dynamic Go imports. Load text only. The chunk
must return a function as its first result. The executor passes exactly
one argument, even for nil. It copies only the first return value; a
function returning no values produces nil.

Copy source and input before `Submit` returns. Reject invalid data or a
full queue synchronously, without creating a job. Copy the result before
closing the runtime. The supported Go values are top-level `nil`, `bool`,
`int64`, finite `float64`, `string`, `[]any` and `map[string]any`. Lua
strings and keys preserve arbitrary bytes. Nested nil would remove a Lua
entry and is rejected. An empty Lua table returns as a record, including
when it started as an empty list. Each copy costs 32 bytes per value,
including the root, plus the length of strings and keys.
Reject cycles, sparse or mixed tables, metatables, functions, threads and
userdata. Copy repeated subtrees by value and charge each copy. No Lua
object or closure crosses the runtime boundary. Contain a binding panic
at the invocation boundary, release resources, report a host failure and
discard the runtime. Errors are detached from the runtime. Use `errors.Is`
with `ErrInput`, `ErrOutput`, `ErrCompile`, `ErrLua`, `ErrQuota`, `ErrHost`
or `ErrTimeout`. `ErrConfig` reports invalid configuration. A binding
must never retain Lua values, and its resource releasers must not panic.
`Run` executes on the calling goroutine, so bindings must not call
`runtime.Goexit`. A queue joins a separate invocation goroutine for each
job. If that goroutine exits early, the queue reports `ErrHost` and can
process the next job.

### Cancellation and delivery

`Cancel` is idempotent, concurrency-safe and returns without waiting for
execution to end. Serialize cancellation and the owner's claim in `Next`
under the same lock. Never call host code while holding it.

| State when cancellation wins | Effect |
| --- | --- |
| Queued | Skip execution. Keep the job's place for an ordered cancellation outcome. |
| Running | Signal the execution context. Retain the slot until the worker has unwound and closed the runtime. |
| Ready | Discard the buffered value or error. Return a cancellation outcome instead. |
| Claimed | The owner already has the outcome. Further cancellation has no effect. |

The submission context includes time in the queue. Derive the execution
timeout when work starts. `Next` checks the submission context when claiming
a result, independently of the execution context released during cleanup.
Explicit cancellation or shutdown wins over a submission deadline. Either
replaces an unclaimed outcome, including an execution error.
An internal timeout applies to execution only. Report it separately from
explicit cancellation, a Lua error, invalid output or an exhausted quota.

`Ready` is a coalesced wake signal. The owner can process a bounded batch
so callbacks posting more work cannot monopolize the loop. `Next` rearms
the wake if ready results remain. `Ready` never closes. Each outcome
identifies the original `*Job` and contains a copied
value or a classified failure. A single owner can claim each job once.
Count queued, running and unclaimed jobs against capacity. The worker
can start the next job while the owner is busy, without waiting for a
callback or an unbuffered send.

`Submit` returns `ErrFull` at capacity and `ErrClosed` after shutdown.
`Close` stops admission and cancels all unclaimed work. The owner can
still drain outcomes. `Wait` waits for worker teardown independently of
delivery. A wait timeout leaves the worker responsible for cleanup; it
does not grant another goroutine permission to close the live runtime.

## Host responsibilities

**Agent.** Register the executor as a service in the agent's component
framework. Resolve plugin dependencies locally, even with no client
attached. Pin the plugin version and tool name for the run. The agent
owns the concurrency limit and each invocation's cancellation handle.

1. The tool adapter reserves the existing tool budget and derives a
   cancellable context from the tool call. Keep the chat, run and function
   call IDs together with the workspace and plugin generation.
2. Call `Run` under that context. The adapter waits for its own invocation
   without holding the toolset lock or waiting for unrelated results.
   Bindings use the host's normal serialization for workspace writes.
3. Serialize the final claim with stop and unload. The adapter rechecks
   the invocation before publishing a result.
   Only the host records the terminal tool event and returns the result
   to the agent. Stop or unload records cancellation once and discards
   late replies. Drain active work before capturing final workspace state
   or marking the run finished.

A handle is process-local. After a restart the host reconciles its journal.
Cancellation cannot undo an external write. Never replay a call solely
because its result was lost. Work surviving a turn needs a separately
defined lifetime.

**Desktop.** Use a serial queue per extension behind this Lua interface:

```lua
local cancel, err = loom.job("jobs.refresh", input, function(result, err)
    -- Runs on the extension's owning Lua loop.
end)
```

The returned function calls `Job.Cancel`. Keep the callback in the owning
runtime. On wake, process pending events before a bounded batch of results,
suppress cancelled or stale ones, and post the rebuilt panel to the native
window. Close on every exit, including load failure, and wait for teardown
before starting the replacement generation. Selection, navigation,
HTTP policy and UI callbacks belong to Desktop. Its adapter allows eight
outstanding jobs and a 15-second execution timeout; other hosts choose
their own limits.

## How to verify it

Check each boundary independently:

- Synchronize on entry to a pure Lua loop, cancel from another goroutine
  and prove the cause is cancellation before a fallback CPU limit. Repeat
  inside protected calls, nested contexts, each coroutine implementation
  and a looping `__close`. Test pre-cancelled calls, suspended accounting
  and a context with no quotas. Verify the next invocation succeeds and
  a child cancellation leaves its parent intact.
- Cancel during an HTTP read and observe cancellation at the server. Hold
  a deliberately uncooperative Go binding behind a gate: `Cancel` must
  return, `Wait` must respect its timeout and no slot may be reused early.
- Race cancellation against submission, execution, claim and shutdown
  under the Go race detector. Stall the owner, fill the queue, check FIFO
  delivery and verify that the next job sees a fresh runtime. Exercise
  malformed input, oversized output, quota failure and teardown.
- Run the same plugin with distinct fake services in independent hosts.
  Stop an agent turn during ranking and unload a plugin with a reply
  pending. Check one terminal journal entry, no stale callback and
  continued service for the other host.
- Test normal and `noquotas` builds. Benchmark the interpreter with
  cancellation disabled and enabled. Report cancellation latency separately
  from runtime startup, transfer cost and steady-state Lua throughput.
