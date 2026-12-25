# Cancellable Lua workers for plugin hosts

**Design proposal.** A Go host should be able to cancel a plugin with one
job handle, whether Lua is waiting for a service or computing a result.
The interpreter observes cancellation while running Lua. An optional
`worker` package runs each invocation in a fresh runtime and wakes the host
when a result is ready. The host keeps ownership of its services, callbacks
and event loop. The APIs below are proposed additions to this fork.

## Start with an agent tool call

Consider a `loom-agent` plugin that reads a report and ranks its rows.
The agent can stop the turn while the plugin is reading, while it is
ranking, or after it finishes but before the agent accepts the result.

```text
  Agent: resolve plugin, bind permitted services, reserve tool budget
       │
       ├── submit(source, copied input) ──► scheduler ──► fresh Lua runtime
       │                                                        │
       ├── job.Cancel() ──► execution context ──┬──► Go service call
       │                                       └──► Lua execution checkpoint
       │
       └── claim result ◄── wake owner ◄── copied outcome after runtime closes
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

Make cancellation useful to embedders independently of the queue. Add a
method alongside `Thread.CallContext`, preserving its existing signature
and the layout of `RuntimeContextDef`:

```go
func (t *Thread) CallWithContext(
    ctx context.Context, def RuntimeContextDef, f func() error,
) (RuntimeContext, error)
```

The caller may invoke a Go cancel function from any goroutine. Only the
thread executing Lua touches the runtime. Calling `SetStopLevel(HardStop)`
on a different goroutine would mutate live interpreter state and could
raise the termination panic on the caller's stack.

- Reject an already cancelled context before invoking `f`. Check again
  before entering and after returning from a Go binding, on resumption
  and before accepting a successful return.
- Check the signal at the opcode checkpoint used for [quotas](../quotas.md).
  Start with a countdown of 10,000 instructions, following the existing
  time check cadence. Keep this countdown independent of quota counters:
  it must work without limits, while accounting is suspended and across
  nested calls. Save the program counter before terminating so a debugger
  sees the interrupted instruction. Preserve the fast path for ordinary
  calls with no tracking.
- Nested calls inherit the outer cancellation signal. A child can add an
  earlier deadline. Check at entry and exit so repeated short calls cannot
  postpone cancellation by restarting the counter. A cancelled parent
  must unwind to its own boundary even if an inner call catches a quota
  termination. A child-only cancellation leaves its parent usable.
- Use the hard termination path on the executing thread. Preserve
  `StatusKilled` and the value form of `ContextTerminationError`; add an
  `Unwrap` method so `errors.Is` can
  distinguish `context.Canceled` and `context.DeadlineExceeded` from a
  resource limit. Preserve a quota failure already raised. A Lua `pcall`,
  `xpcall` or coroutine resume cannot turn cancellation into success.
- Restore parent accounting and release Go resources on every exit.
  On termination, discard pending Lua close handlers. Isolate finalizers
  so they cannot run later in the parent. Host resources need Go cleanup
  independent of Lua. A paused debugger must observe the signal or resume
  before execution can unwind.
- In a `noquotas` build, reject worker construction and requests for
  interpreter cancellation with an explicit unsupported error before
  running plugin code. Keep existing embedding APIs working as today.

An arbitrary Go function can still block. Each binding must pass the
context to its dependencies and check it during long computations.
Bound source loading, compilation and data conversion separately and
check cancellation between phases. Do not promise a wall-clock bound for
code that never reaches a checkpoint. A host requiring forced termination
of such code needs a separate process.

There is a specific coroutine issue to resolve first. `Thread.runLight`
discards pending close handlers on a panic. `Thread.end` currently calls
`cleanupCloseStack` even when forwarding a termination. A looping `__close`
could keep the resumer waiting forever. Both paths must forward termination
exactly once, including when cancellation arrives during normal cleanup.

## Worker contract

The proposed `worker` package imports the runtime. The runtime has no
dependency on queues, plugins or host frameworks. Separate running one
invocation from scheduling it. A host with its own bounded scheduler can
call `Run` directly. An event-driven host can use a serial queue built on
the same executor. The host limits total concurrency across instances.

```go
// Sketch of the host-facing API.
func New(cfg Config) (*Executor, error)
func (e *Executor) Run(ctx context.Context, call Call) (Value, error)
func (e *Executor) Queue(capacity int) (*Queue, error)
func (q *Queue) Submit(ctx context.Context, call Call) (*Job, error)
func (j *Job) Cancel()
func (q *Queue) Ready() <-chan struct{}
func (q *Queue) Next() (Outcome, bool)
func (q *Queue) Close()
func (q *Queue) Wait(ctx context.Context) error
```

`Config` supplies execution budgets, transfer limits and a
trusted function that installs permitted bindings in a new runtime.
`Call` carries an opaque host ID, a diagnostic name, bounded Lua source
and plain input. The host resolves the source and freezes the binding
selection before submission. Authorize each service call at use time so
revocation takes effect during execution. No ambient filesystem, network,
package search path or dynamic Go imports. Load text only. The chunk
returns a function taking one value and returning one value.

Copy source and input before `Submit` returns. Reject invalid data or a
full queue synchronously, without creating a job. Copy the result before
closing the runtime. Allow nil, booleans, integers, finite floats, strings,
dense lists and string-keyed records. Charge keys and entries as well as
string bytes, with separate input and output budgets and a depth bound.
Reject cycles, sparse or mixed tables, metatables, functions, threads and
userdata. Copy repeated subtrees by value and charge each copy. No Lua
object or closure crosses the runtime boundary. Contain a binding panic
at the invocation boundary, release resources, report a host failure and
discard the runtime. Never reuse a failed runtime for the next call.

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
timeout when work starts. Check the submission context when claiming a
result, independently of the execution context released during cleanup.
An internal timeout applies to execution only. Report it separately from
explicit cancellation, a Lua error, invalid output or an exhausted quota.

`Ready` is a coalesced wake signal. On wake the owner calls `Next` until
empty. Each outcome identifies the original job and contains a copied
value or a classified failure. A single owner can claim each job once.
Count queued, running and unclaimed jobs against capacity. The worker
can start the next job while the owner is busy, without waiting for a
callback or an unbuffered send.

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
3. The adapter rechecks the invocation before publishing a result.
   Only the host records the terminal tool event and returns the result
   to the agent. Stop or unload records cancellation once and discards
   late replies. Drain active work before capturing final workspace state
   or marking the run finished.

A handle is process-local. After a restart the host reconciles its journal.
Cancellation cannot undo an external write. Never replay a call solely
because its result was lost. Work surviving a turn needs a separately
defined lifetime.

**Desktop.** Use a serial queue per extension. Keep the prototype's Lua
interface:

```lua
local cancel, err = loom.job("jobs.refresh", input, function(result, err)
    -- Runs on the extension's owning Lua loop.
end)
```

The returned function calls `Job.Cancel`. Keep the callback in the owning
runtime. On wake, drain outcomes there, suppress cancelled or stale ones,
and post the rebuilt panel to the native window. Selection, navigation,
HTTP policy and UI callbacks belong to Desktop. Its prototype allows eight
outstanding jobs and a 15-second execution timeout; other hosts choose
their own limits.

## How to verify it

Land interpreter cancellation first, then the optional worker package,
then the host adapters. Check each boundary independently:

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
