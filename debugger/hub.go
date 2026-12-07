package debugger

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"

	rt "github.com/internetisalie/golua/runtime"
)

// Hub coordinates debugging across 1..N attached *rt.Runtime VMs.
// It is safe for concurrent use by controller goroutines and VM goroutines.
type Hub struct {
	cfg Config

	mu sync.Mutex

	nextTargetID TargetID
	targets      map[TargetID]*target
	targetOrder  []TargetID
	activeTarget TargetID

	baseDir    string
	baseDirGen atomic.Uint64

	// breakpoints maps 1-based line -> normalized file match key -> raw file spec
	// (preserved so SetBaseDir can re-normalize existing breakpoints).
	breakpoints map[int32]map[string]string
	bpCount     int

	// watches holds compiled watches sorted by ascending 1-based ID.
	watches     []*watchEntry
	nextWatchID int

	clientAttached bool
	armNewTargets  bool
	inPausedState  bool
	pausedCount    int
	lastFile       string

	// Controller-visible stops. A controller (MobDebug in particular) expects
	// exactly one pause notification per stop and then a resume command, so
	// at most one stop is "visible" at a time: stopVisible is set when a
	// pause is announced on Events (or is a silent entry pause the
	// controller learns of through LOAD/STACK), and cleared by the next
	// resume command. A non-secondary pause that lands while a stop is
	// visible does not emit; its target stays paused and its id is queued in
	// pendingStops. When the controller resumes, the first still-paused
	// queued target becomes the active target and its stop is announced
	// (an entry pause is announced as a suspend, since the controller has
	// not seen that target stop). Secondary PauseAll freezes never emit.
	stopVisible  bool
	pendingStops []TargetID

	events  chan PauseInfo
	stateCh chan struct{}
}

// NewHub creates a standalone multi-VM debugger Hub.
func NewHub(cfg Config) *Hub {
	return &Hub{
		cfg:         cfg,
		targets:     make(map[TargetID]*target),
		baseDir:     NormalizeBaseDir(cfg.BaseDir),
		breakpoints: make(map[int32]map[string]string),
		events:      make(chan PauseInfo, 64),
		stateCh:     make(chan struct{}),
	}
}

// HasLocals reports whether local variable inspection is available.
func (h *Hub) HasLocals() bool {
	return true
}

// Events returns the channel delivering primary PauseInfo notifications
// (breakpoints, steps, watches, suspends, entry pauses, and unhandled errors).
func (h *Hub) Events() <-chan PauseInfo {
	return h.events
}

func (h *Hub) emitEvent(info PauseInfo) {
	select {
	case h.events <- info:
	default:
		// Drop oldest if buffer is full so a slow/absent consumer never deadlocks a VM.
		select {
		case <-h.events:
		default:
		}
		select {
		case h.events <- info:
		default:
		}
	}
}

func (h *Hub) notifyStateLocked() {
	close(h.stateCh)
	h.stateCh = make(chan struct{})
}

func (h *Hub) hasUnresumingPausedLocked() bool {
	for _, tgt := range h.targets {
		if tgt.status == StatusPaused && !tgt.resuming {
			return true
		}
	}
	return false
}

// Attach registers a *rt.Runtime VM with the Hub and installs a runtime.Debugger hook.
// When no session/breakpoints/watches are active, the hub's Debugger asks for
// no events.  Other Debuggers attached to the runtime are left alone.
func (h *Hub) Attach(name string, r *rt.Runtime, opts ...TargetOption) TargetID {
	var tc targetConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&tc)
		}
	}

	h.mu.Lock()
	h.nextTargetID++
	id := h.nextTargetID
	tgt := &target{
		hub:           h,
		id:            id,
		name:          name,
		rt:            r,
		sourcePrefix:  tc.sourcePrefix,
		sourceMapper:  tc.sourceMapper,
		status:        StatusIdle,
		evalCh:        make(chan func()),
		resumeCh:      make(chan resumeCmd, 1),
		codePathCache: make(map[*rt.Code]cachedPath),
	}
	if h.armNewTargets {
		tgt.stepMode = StepInto
		tgt.initialPause = true
	}
	if h.inPausedState && h.cfg.PauseMode == PauseAll {
		tgt.suspendRequested = true
		tgt.pauseAllSecondary = true
	}
	h.targets[id] = tgt
	h.targetOrder = append(h.targetOrder, id)
	if h.activeTarget == 0 {
		h.activeTarget = id
	}
	// Under h.mu, so that no mask update can come before the handle.
	// Other Debuggers attached to r are not affected.
	tgt.dbg = r.AddDebugger(tgt, tgt.desiredMaskLocked())
	h.notifyStateLocked()
	h.mu.Unlock()
	return id
}

// Detach unregisters a VM from the Hub, detaches its runtime.Debugger hook,
// and unblocks it if currently paused.
func (h *Hub) Detach(id TargetID) {
	h.mu.Lock()
	tgt, ok := h.targets[id]
	if !ok {
		h.mu.Unlock()
		return
	}
	// A paused active target is the controller-visible stop.
	wasVisible := h.stopVisible && h.activeTarget == id && tgt.status == StatusPaused && !tgt.resuming
	delete(h.targets, id)
	for i, tid := range h.targetOrder {
		if tid == id {
			h.targetOrder = append(h.targetOrder[:i], h.targetOrder[i+1:]...)
			break
		}
	}
	if h.activeTarget == id {
		if len(h.targetOrder) > 0 {
			h.activeTarget = h.targetOrder[0]
		} else {
			h.activeTarget = 0
		}
	}
	tgt.detached = true
	h.removePendingLocked(id)
	if tgt.status == StatusPaused && !tgt.resuming {
		tgt.resuming = true
		tgt.resumeCh <- resumeCmd{}
	}
	callOnResume := false
	if h.inPausedState && !h.hasUnresumingPausedLocked() {
		h.inPausedState = false
		callOnResume = true
	}
	if wasVisible {
		h.stopVisible = false
	}
	promoted, promote := h.promotePendingLocked()
	onResume := h.cfg.OnResume
	h.notifyStateLocked()
	h.mu.Unlock()

	tgt.dbg.Remove()
	if callOnResume && onResume != nil {
		onResume()
	}
	if promote {
		h.emitEvent(promoted)
	}
}

// BeginSession activates a debug controller session. When armInitialPause is
// true, all attached targets (and any attached before the first Continue/Done)
// arm StepInto with StopEntry so they pause silently on their next line
// (supporting both WaitOnStart and mid-run attach).
func (h *Hub) BeginSession(armInitialPause bool) {
	h.mu.Lock()
	wasAttached := h.clientAttached
	h.clientAttached = true
	for _, tgt := range h.targets {
		tgt.exitRequested = false
	}
	if armInitialPause {
		h.armNewTargets = true
		for _, tgt := range h.targets {
			if tgt.status != StatusPaused || tgt.resuming {
				tgt.stepMode = StepInto
				tgt.initialPause = true
			}
		}
	}
	h.updateAllMasksLocked()
	onAttach := h.cfg.OnAttach
	h.notifyStateLocked()
	h.mu.Unlock()

	if !wasAttached && onAttach != nil {
		onAttach()
	}
}

// Done detaches the active debug session, clears breakpoints/watches/stepping,
// sets debugMask to 0 on all VMs, and resumes any paused VMs.
func (h *Hub) Done() {
	h.mu.Lock()
	wasAttached := h.clientAttached
	h.clientAttached = false
	h.armNewTargets = false
	h.breakpoints = make(map[int32]map[string]string)
	h.bpCount = 0
	h.watches = nil
	h.nextWatchID = 0
	h.stopVisible = false
	h.pendingStops = nil

	callOnResume := false
	if h.inPausedState {
		h.inPausedState = false
		callOnResume = true
	}

	for _, tgt := range h.targets {
		tgt.resumeGen++
		tgt.stepMode = StepNone
		tgt.stepThread = nil
		tgt.stepDepth = 0
		tgt.suspendRequested = false
		tgt.pauseAllSecondary = false
		tgt.initialPause = false
		tgt.exitRequested = false
		tgt.dbg.SetMask(0)
		if tgt.status == StatusPaused && !tgt.resuming {
			tgt.resuming = true
			tgt.resumeCh <- resumeCmd{}
		}
	}
	onResume := h.cfg.OnResume
	onDetach := h.cfg.OnDetach
	h.notifyStateLocked()
	h.mu.Unlock()

	if callOnResume && onResume != nil {
		onResume()
	}
	if wasAttached && onDetach != nil {
		onDetach()
	}
}

// ReportUncaughtError tells the attached controller that target id (0 =
// active) ended because err escaped its main chunk. Embedders call it from the
// path that runs the program, after the top-level call returned err; the
// MobDebug front end turns it into "401 Error in Execution". Nothing is sent
// when no controller is attached, err is nil, or err is ErrDebugExit.
//
// This is deliberately not driven by the runtime's error hook: that hook fires
// for errors that an outer pcall across a Go boundary or a coroutine.resume
// still catches, and MobDebug only reports errors that end the debuggee.
func (h *Hub) ReportUncaughtError(id TargetID, err error) {
	if err == nil || errors.Is(err, ErrDebugExit) {
		return
	}
	h.mu.Lock()
	attached := h.clientAttached
	info := PauseInfo{Reason: StopError, Error: err}
	if tgt := h.resolveTargetLocked(id); tgt != nil {
		info.TargetID = tgt.id
		info.TargetName = tgt.name
	}
	h.mu.Unlock()
	if attached {
		h.emitEvent(info)
	}
}

// Exit terminates execution on all attached VMs by returning ErrDebugExit from
// their active or next Debugger.OnEvent call.
func (h *Hub) Exit() {
	h.mu.Lock()
	wasAttached := h.clientAttached
	h.clientAttached = false
	h.armNewTargets = false
	h.breakpoints = make(map[int32]map[string]string)
	h.bpCount = 0
	h.watches = nil
	h.nextWatchID = 0
	h.stopVisible = false
	h.pendingStops = nil

	callOnResume := false
	if h.inPausedState {
		h.inPausedState = false
		callOnResume = true
	}

	for _, tgt := range h.targets {
		tgt.exitRequested = true
		tgt.stepMode = StepNone
		tgt.suspendRequested = false
		tgt.pauseAllSecondary = false
		tgt.initialPause = false
		tgt.dbg.SetMask(rt.HookFlagLine)
		if tgt.status == StatusPaused && !tgt.resuming {
			tgt.resuming = true
			tgt.resumeCh <- resumeCmd{exit: true}
		}
	}
	onResume := h.cfg.OnResume
	onDetach := h.cfg.OnDetach
	h.notifyStateLocked()
	h.mu.Unlock()

	if callOnResume && onResume != nil {
		onResume()
	}
	if wasAttached && onDetach != nil {
		onDetach()
	}
}

// SetBaseDir updates the Hub's normalized BASEDIR, invalidates cached paths,
// re-normalizes existing breakpoints, and updates paused file locations for
// any currently paused targets.
func (h *Hub) SetBaseDir(dir string) {
	h.mu.Lock()
	h.baseDir = NormalizeBaseDir(dir)
	h.baseDirGen.Add(1)
	if h.bpCount > 0 {
		rebuilt := make(map[int32]map[string]string, len(h.breakpoints))
		count := 0
		for line, files := range h.breakpoints {
			newFiles := make(map[string]string, len(files))
			for _, raw := range files {
				_, key := NormalizePath(raw, h.baseDir, h.cfg.CaseInsensitive)
				if key != "" {
					if _, exists := newFiles[key]; !exists {
						newFiles[key] = raw
						count++
					}
				}
			}
			if len(newFiles) > 0 {
				rebuilt[line] = newFiles
			}
		}
		h.breakpoints = rebuilt
		h.bpCount = count
	}
	for _, tgt := range h.targets {
		if tgt.status == StatusPaused && !tgt.resuming && tgt.pausedCont != nil {
			var raw string
			if lc, ok := rt.UnwrapCont(tgt.pausedCont).(*rt.LuaCont); ok && lc.Closure != nil && lc.Closure.Code != nil {
				raw = lc.Closure.Code.Source()
			} else if info := tgt.pausedCont.DebugInfo(); info != nil {
				raw = info.Source
			}
			if raw != "" {
				display, _ := tgt.normalizeRawPath(raw, h.baseDir, h.cfg.CaseInsensitive)
				tgt.pausedFile = display
				if tgt.id == h.activeTarget {
					h.lastFile = display
				}
			}
		}
	}
	h.mu.Unlock()
}

// BaseDir returns the current normalized BASEDIR.
func (h *Hub) BaseDir() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.baseDir
}

// LastFile returns the most recently seen normalized file path (used for MobDebug "-" shorthand).
func (h *Hub) LastFile() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastFile
}

// SetBreakpoint records an exact-line breakpoint (matching stock MobDebug SETB).
// Passing file == "-" reuses the last paused/breakpoint file if known.
func (h *Hub) SetBreakpoint(file string, line int32) error {
	if line <= 0 {
		return ErrInvalidLine
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if file == "-" {
		file = h.lastFile
	}
	display, key := NormalizePath(file, h.baseDir, h.cfg.CaseInsensitive)
	if key == "" {
		return ErrInvalidLine
	}
	h.lastFile = display
	files := h.breakpoints[line]
	if files == nil {
		files = make(map[string]string)
		h.breakpoints[line] = files
	}
	if _, exists := files[key]; !exists {
		files[key] = file
		h.bpCount++
	}
	h.updateAllMasksLocked()
	return nil
}

// DeleteBreakpoint removes a breakpoint. Passing file == "*" and line == 0
// clears all breakpoints; file == "*" and line > 0 clears all breakpoints on
// that line. Passing file == "-" uses LastFile().
func (h *Hub) DeleteBreakpoint(file string, line int32) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if file == "*" && line == 0 {
		h.breakpoints = make(map[int32]map[string]string)
		h.bpCount = 0
		h.updateAllMasksLocked()
		return nil
	}
	if line <= 0 {
		return ErrInvalidLine
	}
	if file == "*" {
		if files, ok := h.breakpoints[line]; ok {
			h.bpCount -= len(files)
			delete(h.breakpoints, line)
		}
		h.updateAllMasksLocked()
		return nil
	}
	if file == "-" {
		file = h.lastFile
	}
	_, key := NormalizePath(file, h.baseDir, h.cfg.CaseInsensitive)
	if key == "" {
		return ErrInvalidLine
	}
	if files, ok := h.breakpoints[line]; ok {
		if _, exists := files[key]; exists {
			delete(files, key)
			h.bpCount--
			if len(files) == 0 {
				delete(h.breakpoints, line)
			}
		}
	}
	h.updateAllMasksLocked()
	return nil
}

// ClearBreakpoints removes all registered breakpoints.
func (h *Hub) ClearBreakpoints() {
	_ = h.DeleteBreakpoint("*", 0)
}

// AddWatch compiles and registers a watch expression, returning its 1-based index.
func (h *Hub) AddWatch(expr string) (int, error) {
	unit, err := compileWatch(expr)
	if err != nil {
		return 0, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextWatchID++
	id := h.nextWatchID
	h.watches = append(h.watches, &watchEntry{id: id, expr: expr, unit: unit})
	sort.Slice(h.watches, func(i, j int) bool { return h.watches[i].id < h.watches[j].id })
	h.updateAllMasksLocked()
	return id, nil
}

// RemoveWatch removes a watch by its 1-based index (or 0 to clear all watches).
func (h *Hub) RemoveWatch(idx int) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if idx == 0 {
		h.watches = nil
		h.updateAllMasksLocked()
		return nil
	}
	for i, w := range h.watches {
		if w.id == idx {
			h.watches = append(h.watches[:i], h.watches[i+1:]...)
			h.updateAllMasksLocked()
			return nil
		}
	}
	return ErrInvalidWatch
}

// Watches returns a snapshot map of active watch IDs to expressions.
func (h *Hub) Watches() map[int]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[int]string, len(h.watches))
	for _, w := range h.watches {
		out[w.id] = w.expr
	}
	return out
}

// Targets returns a snapshot of all attached VMs in attachment order.
func (h *Hub) Targets() []TargetInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]TargetInfo, 0, len(h.targetOrder))
	for _, id := range h.targetOrder {
		tgt := h.targets[id]
		out = append(out, TargetInfo{
			ID:     tgt.id,
			Name:   tgt.name,
			Status: tgt.status,
			File:   tgt.pausedFile,
			Line:   tgt.pausedLine,
			Active: tgt.id == h.activeTarget,
		})
	}
	return out
}

// ActiveTarget returns the currently selected TargetID (or 0 if none attached).
func (h *Hub) ActiveTarget() TargetID {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.activeTarget
}

// SelectTarget switches the active target VM by TargetID.
func (h *Hub) SelectTarget(id TargetID) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.targets[id]; !ok {
		return ErrTargetNotFound
	}
	h.activeTarget = id
	// The controller now knows about this target; do not announce it again.
	h.removePendingLocked(id)
	return nil
}

// SelectTargetByName switches the active target VM by exact unique name.
func (h *Hub) SelectTargetByName(name string) (TargetID, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var match TargetID
	count := 0
	for _, id := range h.targetOrder {
		if h.targets[id].name == name {
			match = id
			count++
		}
	}
	if count != 1 {
		return 0, ErrTargetNotFound
	}
	h.activeTarget = match
	h.removePendingLocked(match)
	return match, nil
}

// PausedLocation returns the normalized file and line of a paused target
// (id == 0 selects ActiveTarget).
func (h *Hub) PausedLocation(id TargetID) (file string, line int32, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	tgt := h.resolveTargetLocked(id)
	if tgt == nil || tgt.status != StatusPaused || tgt.resuming {
		return "", 0, false
	}
	return tgt.pausedFile, tgt.pausedLine, true
}

// WaitPaused blocks until target id (or any target if id == 0) is paused, or
// ctx is cancelled. If already paused, it returns immediately.
func (h *Hub) WaitPaused(ctx context.Context, id TargetID) (PauseInfo, error) {
	for {
		h.mu.Lock()
		if id != 0 {
			if tgt, ok := h.targets[id]; ok && tgt.status == StatusPaused && !tgt.resuming && !tgt.announcing {
				info := tgt.pauseInfoLocked()
				h.mu.Unlock()
				return info, nil
			}
		} else {
			if tgt := h.targets[h.activeTarget]; tgt != nil && tgt.status == StatusPaused && !tgt.resuming && !tgt.announcing {
				info := tgt.pauseInfoLocked()
				h.mu.Unlock()
				return info, nil
			}
			for _, tid := range h.targetOrder {
				tgt := h.targets[tid]
				if tgt.status == StatusPaused && !tgt.resuming && !tgt.announcing {
					info := tgt.pauseInfoLocked()
					h.mu.Unlock()
					return info, nil
				}
			}
		}
		ch := h.stateCh
		h.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return PauseInfo{}, ctx.Err()
		}
	}
}

// Continue resumes execution. Under PauseAll, all paused targets resume.
func (h *Hub) Continue(id TargetID) error {
	return h.resumeTarget(id, StepNone, true)
}

// StepInto steps into the next executable line on target id (0 = active).
func (h *Hub) StepInto(id TargetID) error {
	return h.resumeTarget(id, StepInto, false)
}

// StepOver steps over function calls on target id (0 = active).
func (h *Hub) StepOver(id TargetID) error {
	return h.resumeTarget(id, StepOver, false)
}

// StepOut steps out of the current function on target id (0 = active).
func (h *Hub) StepOut(id TargetID) error {
	return h.resumeTarget(id, StepOut, false)
}

func (h *Hub) resumeTarget(id TargetID, mode StepMode, resumeAll bool) error {
	h.mu.Lock()
	h.armNewTargets = false
	tgt := h.resolveTargetLocked(id)
	if tgt == nil {
		h.mu.Unlock()
		return ErrTargetNotFound
	}

	// Configure step state on the focused target.
	tgt.resumeGen++
	tgt.initialPause = false
	tgt.suspendRequested = false
	tgt.pauseAllSecondary = false
	tgt.stepMode = mode
	switch mode {
	case StepOver, StepOut:
		// pausedThread is nil when the target is running; the next line hook
		// then captures the running thread and depth (see OnEvent), as
		// MobDebug does when OVER/OUT arrive while its debuggee runs.
		tgt.stepThread = tgt.pausedThread
		tgt.stepDepth = stackDepth(tgt.pausedCont)
	default:
		tgt.stepThread = nil
		tgt.stepDepth = 0
	}
	tgt.updateMaskLocked()

	if tgt.status == StatusPaused && !tgt.resuming {
		tgt.resuming = true
		tgt.resumeCh <- resumeCmd{}
	}
	h.removePendingLocked(tgt.id)
	// Any resume command ends the controller-visible stop.
	h.stopVisible = false

	if resumeAll && h.cfg.PauseMode == PauseAll {
		for _, other := range h.targets {
			if other == tgt {
				continue
			}
			// Keep a queued breakpoint/step/watch/suspend stop paused so it is
			// announced below rather than lost; queued entry pauses resume.
			if other.status == StatusPaused && !other.resuming && h.isPendingLocked(other.id) && other.pausedReason != StopEntry {
				continue
			}
			h.removePendingLocked(other.id)
			other.resumeGen++
			other.initialPause = false
			other.suspendRequested = false
			other.pauseAllSecondary = false
			other.stepMode = StepNone
			other.stepThread = nil
			other.stepDepth = 0
			other.updateMaskLocked()
			if other.status == StatusPaused && !other.resuming {
				other.resuming = true
				other.resumeCh <- resumeCmd{}
			}
		}
	}

	callOnResume := false
	if h.inPausedState && !h.hasUnresumingPausedLocked() {
		h.inPausedState = false
		callOnResume = true
	}
	promoted, promote := h.promotePendingLocked()

	onResume := h.cfg.OnResume
	h.notifyStateLocked()
	h.mu.Unlock()

	if callOnResume && onResume != nil {
		onResume()
	}
	if promote {
		h.emitEvent(promoted)
	}
	return nil
}

// Suspend requests an asynchronous pause on target id (0 = active target, or
// all targets under PauseAll). No-op on targets already paused.
func (h *Hub) Suspend(id TargetID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if id == 0 && h.cfg.PauseMode == PauseAll {
		for _, tgt := range h.targets {
			if tgt.status != StatusPaused || tgt.resuming {
				tgt.suspendRequested = true
				tgt.updateMaskLocked()
			}
		}
		return
	}
	tgt := h.resolveTargetLocked(id)
	if tgt == nil || (tgt.status == StatusPaused && !tgt.resuming) {
		return
	}
	tgt.suspendRequested = true
	tgt.updateMaskLocked()
}

// DoOnPaused executes fn synchronously on the paused VM goroutine of target id
// (0 = active). Returns ErrNotPaused if the target is not currently paused.
func (h *Hub) DoOnPaused(id TargetID, fn func(t *rt.Thread, c rt.Cont) error) error {
	h.mu.Lock()
	tgt := h.resolveTargetLocked(id)
	if tgt == nil {
		h.mu.Unlock()
		return ErrTargetNotFound
	}
	if tgt.status != StatusPaused || tgt.resuming || tgt.pausedDone == nil {
		h.mu.Unlock()
		return ErrNotPaused
	}
	pausedThread := tgt.pausedThread
	pausedCont := tgt.pausedCont
	pausedDone := tgt.pausedDone
	h.mu.Unlock()

	errCh := make(chan error, 1)
	job := func() {
		errCh <- fn(pausedThread, pausedCont)
	}
	select {
	case tgt.evalCh <- job:
		return <-errCh
	case <-pausedDone:
		return ErrNotPaused
	}
}

// Stack captures the call stack (frames, upvalues, and in Phase 5 locals) of
// paused target id (0 = active).
func (h *Hub) Stack(id TargetID) ([]FrameInfo, error) {
	h.mu.Lock()
	tgt := h.resolveTargetLocked(id)
	if tgt == nil {
		h.mu.Unlock()
		return nil, ErrTargetNotFound
	}
	baseDir := h.baseDir
	baseDirGen := h.baseDirGen.Load()
	caseInsensitive := h.cfg.CaseInsensitive
	h.mu.Unlock()

	var frames []FrameInfo
	err := h.DoOnPaused(tgt.id, func(_ *rt.Thread, c rt.Cont) error {
		frames = tgt.collectStack(c, baseDir, baseDirGen, caseInsensitive)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return frames, nil
}

// Eval compiles and evaluates a Lua chunk in the scope of 1-based frame
// frameLevel (default 1, numbered as in Stack, Go frames included; a Go frame
// has no locals so only globals are visible) on paused target id (0 = active), bounded by
// Config.EvalLimits.
func (h *Hub) Eval(id TargetID, chunk string, frameLevel int) ([]rt.Value, error) {
	h.mu.Lock()
	tgt := h.resolveTargetLocked(id)
	if tgt == nil {
		h.mu.Unlock()
		return nil, ErrTargetNotFound
	}
	limits := h.cfg.EvalLimits
	cfgEnv := h.cfg.EvalEnv
	h.mu.Unlock()

	var results []rt.Value
	err := h.DoOnPaused(tgt.id, func(t *rt.Thread, c rt.Cont) error {
		var evalErr error
		results, evalErr = evalChunkOnVM(tgt.rt, t, c, frameLevel, chunk, limits, cfgEnv)
		return evalErr
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

func (h *Hub) removePendingLocked(id TargetID) {
	for i, pid := range h.pendingStops {
		if pid == id {
			h.pendingStops = append(h.pendingStops[:i], h.pendingStops[i+1:]...)
			return
		}
	}
}

func (h *Hub) isPendingLocked(id TargetID) bool {
	for _, pid := range h.pendingStops {
		if pid == id {
			return true
		}
	}
	return false
}

// promotePendingLocked makes the first queued, still-paused target the
// visible stop (see Hub.stopVisible) and returns the event to emit after
// hub.mu is released. It does nothing while a stop is visible.
func (h *Hub) promotePendingLocked() (PauseInfo, bool) {
	if h.stopVisible {
		return PauseInfo{}, false
	}
	for len(h.pendingStops) > 0 {
		id := h.pendingStops[0]
		h.pendingStops = h.pendingStops[1:]
		tgt := h.targets[id]
		if tgt == nil || tgt.status != StatusPaused || tgt.resuming {
			continue
		}
		h.stopVisible = true
		h.activeTarget = id
		if tgt.pausedFile != "" {
			h.lastFile = tgt.pausedFile
		}
		if h.cfg.PauseMode == PauseAll {
			h.freezeOthersLocked(tgt)
		}
		info := tgt.pauseInfoLocked()
		if info.Reason == StopEntry {
			info.Reason = StopSuspend
		}
		return info, true
	}
	return PauseInfo{}, false
}

// freezeOthersLocked asks every other attached VM to pause silently at its
// next safepoint (PauseAll all-stop).
func (h *Hub) freezeOthersLocked(tgt *target) {
	for _, other := range h.targets {
		if other != tgt && (other.status != StatusPaused || other.resuming) {
			other.suspendRequested = true
			other.pauseAllSecondary = true
			other.updateMaskLocked()
		}
	}
}

func (h *Hub) resolveTargetLocked(id TargetID) *target {
	if id == 0 {
		id = h.activeTarget
	}
	return h.targets[id]
}

func (h *Hub) updateAllMasksLocked() {
	for _, tgt := range h.targets {
		tgt.updateMaskLocked()
	}
}

type resumeCmd struct {
	exit bool
}

type target struct {
	hub          *Hub
	id           TargetID
	name         string
	rt           *rt.Runtime
	dbg          *rt.DebuggerHandle // tgt attached to rt, set in Attach under hub.mu
	sourcePrefix string
	sourceMapper func(string) string

	evalCh   chan func()
	resumeCh chan resumeCmd

	// Protected by hub.mu:
	status           TargetStatus
	stepMode         StepMode
	stepThread       *rt.Thread
	stepDepth        int
	suspendRequested  bool
	pauseAllSecondary bool
	initialPause      bool
	exitRequested     bool
	detached          bool
	resuming          bool
	// announcing is set while a new stop runs OnPause and emits its event,
	// outside the lock; WaitPaused does not report the stop until both are done.
	announcing bool
	resumeGen         uint64

	pausedThread *rt.Thread
	pausedCont   rt.Cont
	pausedFile   string
	pausedLine   int32
	pausedReason StopReason
	pausedWatch  int
	pausedErr    error
	pausedDone   chan struct{}

	// VM-goroutine-local cache (zero locking required inside OnEvent):
	codePathCache map[*rt.Code]cachedPath
}

func (tgt *target) desiredMaskLocked() rt.DebugHookFlags {
	if tgt.detached {
		return 0
	}
	h := tgt.hub
	var mask rt.DebugHookFlags
	if tgt.exitRequested || tgt.stepMode != StepNone || tgt.suspendRequested || h.bpCount > 0 || len(h.watches) > 0 {
		mask |= rt.HookFlagLine
	}
	return mask
}

func (tgt *target) updateMaskLocked() {
	tgt.dbg.SetMask(tgt.desiredMaskLocked())
}

func (tgt *target) pauseInfoLocked() PauseInfo {
	return PauseInfo{
		TargetID:   tgt.id,
		TargetName: tgt.name,
		Reason:     tgt.pausedReason,
		File:       tgt.pausedFile,
		Line:       tgt.pausedLine,
		WatchIndex: tgt.pausedWatch,
		Error:      tgt.pausedErr,
	}
}

func (tgt *target) normalizeRawPath(raw, baseDir string, caseInsensitive bool) (display, key string) {
	mapped := raw
	if tgt.sourceMapper != nil {
		mapped = tgt.sourceMapper(mapped)
	}
	if tgt.hub.cfg.SourceMapper != nil {
		mapped = tgt.hub.cfg.SourceMapper(mapped)
	}
	display, key = NormalizePath(mapped, baseDir, caseInsensitive)
	if tgt.sourcePrefix != "" {
		display, key = applySourcePrefix(display, key, tgt.sourcePrefix, caseInsensitive)
	}
	return display, key
}

// normalizeCodePath returns the cached normalized (display, key) for c.
// Only called on tgt's VM goroutine (no locking needed on codePathCache).
// gen must be snapshotted alongside baseDir under hub.mu so concurrent
// SetBaseDir calls can never poison the cache with a mismatched pair.
func (tgt *target) normalizeCodePath(c *rt.Code, baseDir string, gen uint64, caseInsensitive bool) (display, key string) {
	if c == nil {
		return "", ""
	}
	if cached, ok := tgt.codePathCache[c]; ok && cached.gen == gen {
		return cached.display, cached.key
	}
	display, key = tgt.normalizeRawPath(c.Source(), baseDir, caseInsensitive)
	tgt.codePathCache[c] = cachedPath{gen: gen, display: display, key: key}
	return display, key
}

func (tgt *target) normalizeContPath(c rt.Cont, baseDir string, gen uint64, caseInsensitive bool) (display, key string) {
	if lc, ok := rt.UnwrapCont(c).(*rt.LuaCont); ok && lc.Closure != nil {
		return tgt.normalizeCodePath(lc.Closure.Code, baseDir, gen, caseInsensitive)
	}
	if c != nil {
		if info := c.DebugInfo(); info != nil {
			return tgt.normalizeRawPath(info.Source, baseDir, caseInsensitive)
		}
	}
	return "", ""
}

// OnEvent implements runtime.Debugger.
func (tgt *target) OnEvent(t *rt.Thread, c rt.Cont, event rt.DebugEvent, line int32) error {
	h := tgt.hub

	switch event {
	case rt.DebugEventError:
		// Not used: the runtime raises this event whenever the current run
		// loop has no pcall, which includes errors an outer pcall (across a
		// Go boundary such as table.sort) or coroutine.resume will still
		// catch. Uncaught errors are reported by the embedder through
		// ReportUncaughtError once the program has actually ended.
		return nil

	case rt.DebugEventAbort:
		// Not asked for (see desiredMaskLocked).
		return nil

	case rt.DebugEventLine:
		h.mu.Lock()
		if tgt.detached {
			h.mu.Unlock()
			return nil
		}
		if tgt.exitRequested {
			h.mu.Unlock()
			return ErrDebugExit
		}
		if tgt.status == StatusIdle {
			tgt.status = StatusRunning
		}

		baseDir := h.baseDir
		baseDirGen := h.baseDirGen.Load()
		caseInsensitive := h.cfg.CaseInsensitive
		startGen := tgt.resumeGen

		var (
			shouldPause bool
			reason      StopReason
		)

		// 1. Suspend / initial pause / step checks.
		if tgt.suspendRequested {
			shouldPause = true
			if tgt.initialPause {
				reason = StopEntry
			} else {
				reason = StopSuspend
			}
		} else if tgt.stepMode != StepNone {
			switch tgt.stepMode {
			case StepInto:
				shouldPause = true
				if tgt.initialPause {
					reason = StopEntry
				} else {
					reason = StopStep
				}
			case StepOver, StepOut:
				if tgt.stepThread == nil {
					// Step requested while running: this line is the origin.
					tgt.stepThread = t
					tgt.stepDepth = stackDepth(c)
					break
				}
				if tgt.stepMode == StepOut {
					if t == tgt.stepThread {
						if stackDepth(c) < tgt.stepDepth {
							shouldPause = true
							reason = StopStep
						}
					} else if tgt.stepThread.Status() != rt.ThreadOK {
						// Stepped coroutine yielded or finished: pause in the resumer right after resume returns.
						shouldPause = true
						reason = StopStep
					}
					break
				}
				if t == tgt.stepThread {
					if stackDepth(c) <= tgt.stepDepth {
						shouldPause = true
						reason = StopStep
					}
				} else if tgt.stepThread.Status() != rt.ThreadOK {
					// Stepped coroutine yielded or finished: pause in the resumer right after resume returns.
					shouldPause = true
					reason = StopStep
				}
			}
		}

		// 2. Breakpoint check (O(1) line map lookup before path normalization).
		if !shouldPause && h.bpCount > 0 {
			if files := h.breakpoints[line]; len(files) > 0 {
				_, key := tgt.normalizeContPath(c, baseDir, baseDirGen, caseInsensitive)
				if _, hit := files[key]; hit {
					shouldPause = true
					reason = StopBreakpoint
				}
			}
		}

		// 3. Snapshot watches if not already pausing.
		var watches []*watchEntry
		var evalLimits rt.RuntimeResources
		var cfgEnv func(*rt.Thread, rt.Cont) *rt.Table
		if !shouldPause && len(h.watches) > 0 {
			watches = make([]*watchEntry, len(h.watches))
			copy(watches, h.watches)
			evalLimits = h.cfg.EvalLimits
			cfgEnv = h.cfg.EvalEnv
		}
		h.mu.Unlock()

		// Evaluate watches outside hub.mu so controller commands are never blocked.
		watchIdx := 0
		if !shouldPause && len(watches) > 0 {
			if idx, matched := evalWatchesOnVM(tgt.rt, t, c, watches, evalLimits, cfgEnv); matched {
				shouldPause = true
				reason = StopWatch
				watchIdx = idx
			}
		}

		if !shouldPause {
			return nil
		}

		return tgt.pause(t, c, reason, line, watchIdx, startGen)
	}

	return nil
}

func (tgt *target) pause(t *rt.Thread, c rt.Cont, reason StopReason, line int32, watchIdx int, startGen uint64) error {
	h := tgt.hub
	resumeAccounting := tgt.rt.SuspendAccounting()
	defer resumeAccounting()

	h.mu.Lock()
	if tgt.exitRequested {
		h.mu.Unlock()
		return ErrDebugExit
	}
	if tgt.detached || tgt.resumeGen != startGen {
		h.mu.Unlock()
		return nil
	}

	file, _ := tgt.normalizeContPath(c, h.baseDir, h.baseDirGen.Load(), h.cfg.CaseInsensitive)

	isSecondary := tgt.pauseAllSecondary && reason == StopSuspend
	pausedDone := make(chan struct{})
	tgt.status = StatusPaused
	tgt.stepMode = StepNone
	tgt.stepThread = nil
	tgt.stepDepth = 0
	tgt.suspendRequested = false
	tgt.pauseAllSecondary = false
	tgt.initialPause = false
	tgt.resuming = false
	tgt.announcing = true
	tgt.pausedThread = t
	tgt.pausedCont = c
	tgt.pausedFile = file
	tgt.pausedLine = line
	tgt.pausedReason = reason
	tgt.pausedWatch = watchIdx
	tgt.pausedErr = nil
	tgt.pausedDone = pausedDone
	h.pausedCount++
	callOnPause := false
	if !h.inPausedState {
		h.inPausedState = true
		callOnPause = true
	}
	// Exactly one controller-visible stop at a time (see Hub.stopVisible).
	emitEvt := false
	if !isSecondary {
		if !h.stopVisible {
			h.stopVisible = true
			h.activeTarget = tgt.id
			if file != "" {
				h.lastFile = file
			}
			emitEvt = true
		} else {
			h.pendingStops = append(h.pendingStops, tgt.id)
		}
	}
	info := tgt.pauseInfoLocked()

	// Under PauseAll, freeze every other attached VM at its next safepoint.
	if h.cfg.PauseMode == PauseAll {
		h.freezeOthersLocked(tgt)
	}

	onPause := h.cfg.OnPause
	h.notifyStateLocked()
	h.mu.Unlock()

	if callOnPause && onPause != nil {
		onPause(info)
	}
	if emitEvt {
		h.emitEvent(info)
	}
	h.mu.Lock()
	tgt.announcing = false
	h.notifyStateLocked()
	h.mu.Unlock()

	var exitErr error
	for {
		select {
		case fn := <-tgt.evalCh:
			fn()
		case cmd := <-tgt.resumeCh:
			if cmd.exit {
				exitErr = ErrDebugExit
			}
			goto done
		}
	}

done:
	h.mu.Lock()
	close(pausedDone)
	tgt.pausedDone = nil
	tgt.pausedThread = nil
	tgt.pausedCont = nil
	tgt.pausedErr = nil
	tgt.resuming = false
	h.pausedCount--
	callOnResume := false
	if h.pausedCount == 0 && h.inPausedState {
		h.inPausedState = false
		callOnResume = true
	}
	if exitErr != nil || tgt.detached {
		tgt.status = StatusIdle
	} else {
		tgt.status = StatusRunning
	}
	tgt.updateMaskLocked()
	onResume := h.cfg.OnResume
	h.notifyStateLocked()
	h.mu.Unlock()

	if callOnResume && onResume != nil {
		onResume()
	}

	return exitErr
}
