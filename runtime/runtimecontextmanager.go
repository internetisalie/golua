//go:build !noquotas
// +build !noquotas

package runtime

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/internetisalie/golua/safeio"
)

const QuotasAvailable = true

// When tracking time, the runtimeContextManager will take the opportunity to
// update the time spent in the context when the CPU is increased.  It doesn't
// do that every time because it would slow down the runtime too much for little
// benefit.  This value sets the amount of CPU required that triggers a time
// update.
const cpuThresholdIncrement = 10000

type runtimeContextManager struct {
	hardLimits    RuntimeResources
	softLimits    RuntimeResources
	usedResources RuntimeResources
	budget        continuationBudget

	requiredFlags ComplianceFlags

	status RuntimeContextStatus

	// The termination of the context, once status is StatusKilled.
	termination error

	parent *runtimeContextManager

	messageHandler Callable

	// The continuation that was running when the context started: the
	// protected calls further down its chain were made outside the context.
	startCont Cont

	trackCpu         bool
	trackOps         bool // CPU accounting or a cancellation checkpoint
	trackMem         bool
	trackTime        bool
	suspendDepth     int
	suspendedAt      time.Time
	savedCpu         bool
	savedMem         bool
	savedTime        bool
	stopLevel        StopLevel
	startTime        uint64
	nextCpuThreshold uint64
	cancelScope      *cancellationScope

	weakRefPool *WeakPool
	gcPolicy    GCPolicy

	fsAccess *safeio.FSAccess

	// workDir is the directory relative paths resolve against, or empty for
	// the process's working directory.
	workDir string
}

var _ RuntimeContext = (*runtimeContextManager)(nil)

func (m *runtimeContextManager) initRoot() {
	m.gcPolicy = IsolateGCPolicy
	m.weakRefPool = NewWeakPool()
	m.fsAccess = safeio.Unrestricted
}

func (m *runtimeContextManager) HardLimits() RuntimeResources {
	return m.hardLimits
}

func (m *runtimeContextManager) SoftLimits() RuntimeResources {
	return m.softLimits
}

func (m *runtimeContextManager) UsedResources() RuntimeResources {
	return m.usedResources
}

func (m *runtimeContextManager) Status() RuntimeContextStatus {
	return m.status
}

func (m *runtimeContextManager) setStatus(st RuntimeContextStatus) {
	m.status = st
}

func (m *runtimeContextManager) RequiredFlags() ComplianceFlags {
	return m.requiredFlags
}

func (m *runtimeContextManager) CheckRequiredFlags(flags ComplianceFlags) error {
	missingFlags := m.requiredFlags &^ flags
	if missingFlags != 0 {
		return fmt.Errorf("missing flags: %s", strings.Join(missingFlags.Names(), " "))
	}
	return nil
}

func (m *runtimeContextManager) Parent() RuntimeContext {
	return m.parent
}

func (m *runtimeContextManager) SetStopLevel(stopLevel StopLevel) {
	m.stopLevel |= stopLevel
	if stopLevel&HardStop != 0 && m.status == StatusLive {
		m.KillContext()
	}
}

func (m *runtimeContextManager) Due() bool {
	return m.stopLevel&SoftStop != 0 || !m.softLimits.Dominates(m.usedResources)
}

func (m *runtimeContextManager) RuntimeContext() RuntimeContext {
	return m
}

func (m *runtimeContextManager) PushContext(ctx RuntimeContextDef) {
	if ctx.FSAccess != nil && ctx.FSAccess.Parent() != m.fsAccess {
		panic("RuntimeContextDef.FSAccess must be derived from the current context's FSAccess")
	}
	if m.trackTime {
		// The parent can expire before the child takes ownership.
		if ctx.FSAccess != nil {
			defer func() {
				if m.fsAccess != ctx.FSAccess {
					_ = ctx.FSAccess.Close()
				}
			}()
		}
		m.updateTimeUsed()
	}
	parent := *m
	m.startTime = now()
	m.hardLimits = m.hardLimits.Remove(m.usedResources).Merge(ctx.HardLimits)
	m.softLimits = m.hardLimits.Merge(m.softLimits).Merge(ctx.SoftLimits)
	m.usedResources = RuntimeResources{}
	m.requiredFlags |= ctx.RequiredFlags

	if ctx.HardLimits.Cpu > 0 {
		m.requiredFlags |= ComplyCpuSafe
	}
	if ctx.HardLimits.Memory > 0 {
		m.requiredFlags |= ComplyMemSafe
	}
	if ctx.HardLimits.Millis > 0 {
		m.requiredFlags |= ComplyTimeSafe
	}
	if ctx.FSAccess != nil {
		m.fsAccess = ctx.FSAccess
		m.requiredFlags |= ComplyIoSafe
	} else if m.requiredFlags&ComplyIoSafe != 0 && m.fsAccess.IsUnrestricted() {
		m.fsAccess = safeio.NoAccess
	}
	m.trackTime = m.hardLimits.Millis > 0 || m.softLimits.Millis > 0
	m.trackCpu = m.hardLimits.Cpu > 0 || m.softLimits.Cpu > 0 || m.trackTime
	m.trackOps = m.trackCpu || m.cancelScope != nil
	m.trackMem = m.hardLimits.Memory > 0 || m.softLimits.Memory > 0
	m.resetBudget()
	m.suspendDepth = 0
	m.workDir = resolveWorkDir(m.workDir, ctx.WorkDir)
	m.status = StatusLive
	m.termination = nil
	m.messageHandler = ctx.MessageHandler
	m.parent = &parent
	if m.cancelScope != nil || ctx.GCPolicy == IsolateGCPolicy || ctx.HardLimits.Millis > 0 || ctx.HardLimits.Cpu > 0 || ctx.HardLimits.Memory > 0 {
		m.weakRefPool = NewWeakPool()
		m.gcPolicy = IsolateGCPolicy
	} else {
		m.weakRefPool = parent.weakRefPool
		m.gcPolicy = ShareGCPolicy
	}
}

func (m *runtimeContextManager) GCPolicy() GCPolicy {
	return m.gcPolicy
}

func (m *runtimeContextManager) PopContext() (ctx RuntimeContext) {
	if m == nil || m.parent == nil {
		return nil
	}
	// A userdata releaser is host code. Even if it panics, close the
	// filesystem and restore the parent before the panic goes any further.
	defer func() {
		if m.fsAccess != m.parent.fsAccess {
			_ = m.fsAccess.Close()
		}
		if m.cancelScope != nil && m.status != StatusKilled {
			m.recordCancellation()
		}
		if m.cancelScope != nil && m.cancelScope != m.parent.cancelScope {
			// A nested result may retain a parent snapshot. Don't let
			// that snapshot retain the host's context and its values.
			*m.cancelScope = cancellationScope{}
		}
		mCopy := *m
		mCopy.cancelScope = nil
		if mCopy.status == StatusLive {
			mCopy.status = StatusDone
		}
		ctx = &mCopy
		// Each charge can terminate the parent. Restore it first so that
		// the next pop always removes the right context.
		*m = *m.parent
		// A CPU or time limit may interrupt the first check. As with
		// LinearRequire, record both charges before checking either.
		if m.trackMem {
			m.usedResources.Memory += mCopy.usedResources.Memory
		}
		m.RequireCPU(mCopy.usedResources.Cpu)
		m.RequireMem(0)
		if m.trackTime {
			m.updateTimeUsed()
		}
	}()
	if m.gcPolicy == IsolateGCPolicy {
		m.weakRefPool.ExtractAllMarkedFinalize()
		releaseResources(m.weakRefPool.ExtractAllMarkedRelease())
	}
	return
}

// SuspendAccounting pauses CPU, memory, and wall-clock time accounting on the
// active runtime context until the returned resume function is called.
// Nested calls are reference-counted: tracking flags and wall-clock startTime
// adjustments are applied once when the outermost suspension ends.
// Elapsed monotonic time while suspended is added to startTime across the
// active context chain so paused time never trips time limits.
func (m *runtimeContextManager) SuspendAccounting() func() {
	if m.suspendDepth == 0 {
		m.suspendedAt = time.Now()
		if m.trackTime && m.startTime > 0 {
			if n := now(); n >= m.startTime {
				m.usedResources.Millis = n - m.startTime
			}
		}
		m.savedCpu = m.trackCpu
		m.savedMem = m.trackMem
		m.savedTime = m.trackTime
		m.trackCpu = false
		m.trackOps = m.cancelScope != nil
		m.trackMem = false
		m.trackTime = false
	}
	m.suspendDepth++
	var once sync.Once
	return func() {
		once.Do(func() {
			if m.suspendDepth <= 0 {
				return
			}
			m.suspendDepth--
			if m.suspendDepth > 0 {
				return
			}
			if elapsedMs := time.Since(m.suspendedAt).Milliseconds(); elapsedMs > 0 {
				elapsed := uint64(elapsedMs)
				for ctx := m; ctx != nil; ctx = ctx.parent {
					if ctx.startTime > 0 {
						ctx.startTime += elapsed
					}
				}
			}
			m.trackCpu = m.savedCpu
			m.trackOps = m.trackCpu || m.cancelScope != nil
			m.trackMem = m.savedMem
			m.trackTime = m.savedTime
		})
	}
}

// PushIsolatedEvalContext pushes a nested runtime context for debugger
// evaluations (EXEC / watches) that isolates resource accounting from the
// parent context while inheriting the parent's compliance flags, filesystem
// access, working directory, and message handler.
//
// When limits is all zeros (unlimited), this is a no-op so accounting stays as
// the caller configured it (typically suspended via SuspendAccounting).
// Otherwise, the evaluation runs with its own hard limits (not clamped by the
// parent's remaining budget), and popping restores the parent without charging
// the evaluation's usage or propagating termination to the parent.
//
// Note: non-zero Cpu, Memory, or Millis limits add ComplyCpuSafe,
// ComplyMemSafe, or ComplyTimeSafe to requiredFlags (same as PushContext).
// Values allocated during evaluation and stored into the paused program survive
// pop without being charged to the parent.
func (m *runtimeContextManager) PushIsolatedEvalContext(limits RuntimeResources) func() {
	if limits == (RuntimeResources{}) {
		return func() {}
	}
	parent := *m
	m.hardLimits = limits
	m.softLimits = limits
	m.usedResources = RuntimeResources{}
	m.startTime = now()
	m.nextCpuThreshold = cpuThresholdIncrement
	if limits.Cpu > 0 {
		m.requiredFlags |= ComplyCpuSafe
	}
	if limits.Memory > 0 {
		m.requiredFlags |= ComplyMemSafe
	}
	if limits.Millis > 0 {
		m.requiredFlags |= ComplyTimeSafe
	}
	m.trackTime = limits.Millis > 0
	m.trackCpu = limits.Cpu > 0 || m.trackTime
	m.trackOps = m.trackCpu || m.cancelScope != nil
	m.trackMem = limits.Memory > 0
	m.resetBudget()
	m.suspendDepth = 0
	m.stopLevel = 0
	m.status = StatusLive
	m.termination = nil
	m.weakRefPool = NewWeakPool()
	m.gcPolicy = IsolateGCPolicy
	m.parent = &parent
	var once sync.Once
	return func() {
		once.Do(func() {
			if m.parent == nil {
				return
			}
			defer func() { *m = *m.parent }()
			m.weakRefPool.ExtractAllMarkedFinalize()
			releaseResources(m.weakRefPool.ExtractAllMarkedRelease())
		})
	}
}

func (m *runtimeContextManager) RequireCPU(cpuAmount uint64) {
	if m.trackCpu {
		// The path with limit is "outlined" so RequireCPU can be inlined,
		// minimising the overhead when there is no limit.
		m.requireCPU(cpuAmount, false)
	}
}

// Keep the untracked opcode path to a single inlined test. The run loop
// keeps pc local, so save it before either check can report a debugger abort.
func (m *runtimeContextManager) requireOpCPU(c *LuaCont, pc int32) {
	if m.trackOps {
		c.pc = pc
		m.requireCPU(1, true)
	}
}

//go:noinline
func (m *runtimeContextManager) requireCPU(cpuAmount uint64, opcode bool) {
	// Only the opcode path can reach here with CPU accounting disabled.
	if m.trackCpu {
		if m.stopLevel&HardStop != 0 {
			m.KillContext()
		}
		cpuUsed := m.usedResources.Cpu + cpuAmount
		// Record the amount before testing the limit. Some callers (e.g.
		// pattern matching) charge after doing the work; the parent must
		// still be charged if that request terminates this context.
		m.usedResources.Cpu = cpuUsed
		if atLimit(cpuUsed, m.hardLimits.Cpu) {
			m.TerminateContext("CPU limit of %d exceeded", m.hardLimits.Cpu)
		}
		if m.trackTime && m.nextCpuThreshold <= cpuUsed {
			m.nextCpuThreshold = cpuUsed + cpuThresholdIncrement
			m.updateTimeUsed()
		}
	}
	if s := m.cancelScope; opcode && s != nil {
		*s.remaining--
		if *s.remaining == 0 {
			*s.remaining = cpuThresholdIncrement
			m.checkCancellation()
		}
	}
}

func (m *runtimeContextManager) UnusedCPU() uint64 {
	return m.hardLimits.Cpu - m.usedResources.Cpu
}

func (m *runtimeContextManager) RequireMem(memAmount uint64) {
	if m.trackMem {
		// The path with limit is "outlined" so RequireMem can be inlined,
		// minimising the overhead when there is no limit.
		m.requireMem(memAmount)
	}
}

//go:noinline
func (m *runtimeContextManager) requireMem(memAmount uint64) {
	if m.stopLevel&HardStop != 0 {
		m.KillContext()
	}
	memUsed := m.usedResources.Memory + memAmount
	// The amount is recorded before the limit is tested, so that it counts
	// even if it terminates the context.  Some callers have the memory in use
	// by the time they ask for it (a table that grows does), and without this
	// a context terminated by such a request would charge its parent nothing
	// for memory that can outlive it.
	m.usedResources.Memory = memUsed
	if atLimit(memUsed, m.hardLimits.Memory) {
		m.TerminateContext("memory limit of %d exceeded", m.hardLimits.Memory)
	}
}

func (m *runtimeContextManager) RequireSize(sz uintptr) (mem uint64) {
	mem = uint64(sz)
	m.RequireMem(mem)
	return
}

func (m *runtimeContextManager) RequireArrSize(sz uintptr, n int) (mem uint64) {
	mem = uint64(sz) * uint64(n)
	m.RequireMem(mem)
	return
}

func (m *runtimeContextManager) RequireBytes(n int) (mem uint64) {
	mem = uint64(n)
	m.RequireMem(mem)
	return
}

func (m *runtimeContextManager) ReleaseMem(memAmount uint64) {
	// TODO: think about what to do when memory is released when unwinding from
	// a quota exceeded error
	if m.trackMem && m.hardLimits.Memory > 0 {
		if memAmount <= m.usedResources.Memory {
			m.usedResources.Memory -= memAmount
		} else {
			panic("Too much mem released")
		}
	}
}

func (m *runtimeContextManager) ReleaseSize(sz uintptr) {
	m.ReleaseMem(uint64(sz))
}

func (m *runtimeContextManager) ReleaseArrSize(sz uintptr, n int) {
	m.ReleaseMem(uint64(sz) * uint64(n))
}

func (m *runtimeContextManager) ReleaseBytes(n int) {
	m.ReleaseMem(uint64(n))
}

func (m *runtimeContextManager) UnusedMem() uint64 {
	return m.hardLimits.Memory - m.usedResources.Memory
}

func (m *runtimeContextManager) updateTimeUsed() {
	if n := now(); n >= m.startTime {
		m.usedResources.Millis = n - m.startTime
	}
	if atLimit(m.usedResources.Millis, m.hardLimits.Millis) {
		m.TerminateContext("time limit of %d exceeded", m.hardLimits.Millis)
	}
}

// LinearUnused returns an amount of resource combining memory and cpu.  It is
// useful when calling functions whose time complexity is a linear function of
// the size of their output.  As cpu ticks are "smaller" than memory ticks, the
// cpuFactor arguments allows specifying an increased "weight" for cpu ticks.
func (m *runtimeContextManager) LinearUnused(cpuFactor uint64) uint64 {
	mem := m.UnusedMem()
	cpu := m.UnusedCPU() * cpuFactor
	switch {
	case cpu == 0:
		return mem
	case mem == 0:
		return cpu
	case cpu > mem:
		return mem
	default:
		return cpu
	}
}

// LinearRequire can be used to actually consume (part of) the resource budget
// returned by LinearUnused (with the same cpuFactor).  It requests amt of
// memory and amt / cpuFactor of CPU.
//
// Both amounts are recorded before either limit is tested, so they both count
// when one of them terminates the context.
func (m *runtimeContextManager) LinearRequire(cpuFactor uint64, amt uint64) {
	if m.trackMem {
		m.usedResources.Memory += amt
	}
	m.RequireCPU(amt / cpuFactor)
	// The memory is recorded already: this tests its limit.
	m.RequireMem(0)
}

// terminationError returns the error that terminated the current context, or
// nil if it is not terminated.
func (m *runtimeContextManager) terminationError() error {
	if m.status != StatusKilled {
		return nil
	}
	return m.termination
}

// KillContext forcefully terminates the context with the message "force kill".
func (m *runtimeContextManager) KillContext() {
	m.TerminateContext("force kill")
}

// TerminateContext forcefully terminates the context with the given message.
func (m *runtimeContextManager) TerminateContext(format string, args ...interface{}) {
	if m.status != StatusLive {
		return
	}
	m.status = StatusKilled
	err := ContextTerminationError{
		message: fmt.Sprintf(format, args...),
	}
	m.termination = err
	panic(err)
}

// FSAccess returns the filesystem access allowed in the current context.
func (m *runtimeContextManager) FSAccess() *safeio.FSAccess {
	return m.fsAccess
}

// WorkDir returns the directory relative paths resolve against in the current
// context, or the empty string for the process's working directory.
func (m *runtimeContextManager) WorkDir() string {
	return m.workDir
}

// Current unix time in ms
func now() uint64 {
	return uint64(time.Now().UnixNano() / 1e6)
}
