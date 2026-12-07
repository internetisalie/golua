package debugger

import (
	"errors"

	rt "github.com/internetisalie/golua/runtime"
)

type debugExitError struct{}

func (debugExitError) Error() string     { return "debugger exit" }
func (debugExitError) Uncatchable() bool { return true }

var (
	// ErrDebugExit is returned from Debugger.OnEvent when the controller issues
	// an EXIT command. It implements runtime.UncatchableError so Lua pcall/xpcall
	// cannot swallow it. Embedders / CLI runners can check errors.Is(err, ErrDebugExit)
	// to distinguish a clean debugger-requested stop from a Lua runtime error.
	ErrDebugExit error = debugExitError{}

	// ErrTargetNotFound is returned when an operation references an unknown TargetID or name.
	ErrTargetNotFound = errors.New("debugger target not found")

	// ErrNotPaused is returned when an operation requires a paused target (e.g. Eval/Stack).
	ErrNotPaused = errors.New("debugger target is not paused")

	// ErrInvalidWatch is returned when deleting a watch index that does not exist.
	ErrInvalidWatch = errors.New("invalid watch index")

	// ErrInvalidStackLevel is returned by Eval when the requested frame level
	// is beyond the paused target's call stack.
	ErrInvalidStackLevel = errors.New("invalid stack level")

	// ErrInvalidLine is returned when setting or deleting a breakpoint on an invalid line.
	ErrInvalidLine = errors.New("invalid breakpoint line")
)

// TargetID uniquely identifies an attached *rt.Runtime VM within a Hub.
type TargetID uint64

// TargetStatus describes the current execution state of an attached VM.
type TargetStatus string

const (
	StatusIdle    TargetStatus = "idle"
	StatusRunning TargetStatus = "running"
	StatusPaused  TargetStatus = "paused"
)

// PauseMode controls how the Hub coordinates multiple attached VMs when one stops.
type PauseMode int

const (
	// PauseSingle pauses only the VM that triggered the stop event.
	PauseSingle PauseMode = iota
	// PauseAll pauses all attached VMs whenever any VM hits a breakpoint, watch,
	// step, or suspend request (all-stop mode).
	PauseAll
)

// StopReason explains why a target VM paused or stopped.
type StopReason string

const (
	StopEntry      StopReason = "entry"
	StopBreakpoint StopReason = "breakpoint"
	StopStep       StopReason = "step"
	StopWatch      StopReason = "watch"
	StopSuspend    StopReason = "suspend"
	StopError      StopReason = "error"
)

// StepMode specifies the active stepping state for a target VM.
type StepMode uint8

const (
	StepNone StepMode = iota
	StepInto
	StepOver
	StepOut
)

// PauseInfo describes a stop event emitted by the Hub.
type PauseInfo struct {
	TargetID   TargetID
	TargetName string
	Reason     StopReason
	File       string
	Line       int32
	WatchIndex int
	Error      error
}

// TargetInfo is a snapshot of an attached VM exposed to protocol front ends
// (e.g. MobDebug THREADS / DAP threads).
type TargetInfo struct {
	ID     TargetID
	Name   string
	Status TargetStatus
	File   string
	Line   int32
	Active bool
}

// Config configures a Hub instance. All fields have sensible zero defaults.
type Config struct {
	// PauseMode chooses single-VM vs all-stop multi-VM coordination.
	PauseMode PauseMode

	// BaseDir is the base directory stripped from source paths to produce
	// BASEDIR-relative paths (matching MobDebug BASEDIR semantics).
	BaseDir string

	// CaseInsensitive enables case-insensitive file matching for breakpoints
	// and BASEDIR prefix stripping.
	CaseInsensitive bool

	// EvalLimits bounds EXEC and watch evaluations in an isolated runtime
	// context without charging or killing the paused VM. Zero means unlimited.
	EvalLimits rt.RuntimeResources

	// OnAttach is called when a debug controller attaches / activates debugging.
	OnAttach func()
	// OnDetach is called when a debug controller detaches (Done / Close).
	OnDetach func()

	// OnPause is called when execution transitions from running to paused,
	// before WaitPaused reports the stop.
	OnPause func(PauseInfo)
	// OnResume is called when execution transitions from paused back to running.
	OnResume func()

	// SourceMapper optionally transforms raw Lua chunk names before path
	// normalization (e.g. mapping virtual bot chunk names to disk paths).
	SourceMapper func(source string) string

	// EvalEnv optionally overrides the environment table used for EXEC and
	// watch evaluations on a paused frame.
	EvalEnv func(t *rt.Thread, cont rt.Cont) *rt.Table
}

// TargetOption customizes an attached *rt.Runtime target.
type TargetOption func(*targetConfig)

type targetConfig struct {
	sourcePrefix string
	sourceMapper func(string) string
}

// WithSourcePrefix prepends a virtual directory prefix (e.g. "botA") to
// normalized source paths for this target so breakpoints and stack frames
// disambiguate multiple VMs running identically named scripts.
func WithSourcePrefix(prefix string) TargetOption {
	return func(tc *targetConfig) {
		tc.sourcePrefix = cleanPrefix(prefix)
	}
}

// WithTargetSourceMapper configures a per-target source mapper applied before
// the Hub's global SourceMapper and path normalization.
func WithTargetSourceMapper(fn func(source string) string) TargetOption {
	return func(tc *targetConfig) {
		tc.sourceMapper = fn
	}
}
