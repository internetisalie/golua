package mobdebug

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/internetisalie/golua/debugger"
	rt "github.com/internetisalie/golua/runtime"
)

const (
	// DefaultAddr is the standard MobDebug controller loopback address.
	DefaultAddr = "127.0.0.1:8172"

	defaultInitialPauseWait = 500 * time.Millisecond
	closeDrainTimeout       = 200 * time.Millisecond
	maxCommandLineBytes     = 4 << 20 // 4 MiB max single wire command line
)

var errLineTooLong = errors.New("command line exceeds maximum length")

func readBoundedLine(r *bufio.Reader, maxBytes int) (string, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(buf)+len(frag) > maxBytes {
			return "", errLineTooLong
		}
		if err == nil {
			if len(buf) == 0 {
				return string(frag), nil
			}
			buf = append(buf, frag...)
			return string(buf), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			buf = append(buf, frag...)
			continue
		}
		if len(frag) > 0 {
			buf = append(buf, frag...)
		}
		return string(buf), err
	}
}

var (
	reCommand = regexp.MustCompile(`^([A-Z]+)(?:\s|$)`)
	reSetDelB = regexp.MustCompile(`^[A-Z]+\s+(.+?)\s+(\d+)\s*$`)
	reSetW    = regexp.MustCompile(`^[A-Z]+\s+(.+?)\s*$`)
	reDelW    = regexp.MustCompile(`^[A-Z]+\s+(\d+)\s*$`)
	reBaseDir = regexp.MustCompile(`^[A-Z]+\s+(.+?)\s*$`)
	reLoad    = regexp.MustCompile(`^[A-Z]+\s+(\d+)\s+(\S.*)$`)
	reExec    = regexp.MustCompile(`^[A-Z]+\s+(.+)$`)
	reOutput  = regexp.MustCompile(`^[A-Z]+\s+(\w+)\s+([dcr])\s*$`)
	reThread  = regexp.MustCompile(`^[A-Z]+\s+(.+?)\s*$`)
)

// Server implements the MobDebug v0.805 wire protocol (plus HELLO, THREADS,
// and THREAD extensions) on top of a debugger.Hub.
type Server struct {
	hub *debugger.Hub

	// InitialPauseWait bounds how long STACK/LOAD/EXEC/OVER/OUT wait for an
	// armed initial or mid-run attach pause to land right after connect.
	// Defaults to 500ms if zero.
	InitialPauseWait time.Duration

	mu          sync.Mutex
	listener    net.Listener
	active      *session
	outputModes map[string]OutputMode
	writers     []*outputWriter
	stateCh     chan struct{}
	closed      bool

	wg sync.WaitGroup
}

// NewServer creates a MobDebug protocol server backed by hub.
func NewServer(hub *debugger.Hub) *Server {
	return &Server{
		hub:              hub,
		InitialPauseWait: defaultInitialPauseWait,
		outputModes:      make(map[string]OutputMode),
		stateCh:          make(chan struct{}),
	}
}

func (s *Server) notifyStateLocked() {
	close(s.stateCh)
	s.stateCh = make(chan struct{})
}

func (s *Server) initialPauseWait() time.Duration {
	if s.InitialPauseWait > 0 {
		return s.InitialPauseWait
	}
	return defaultInitialPauseWait
}

// Connect dials a listening MobDebug controller (e.g. Lunar, ZeroBrane Studio,
// or mobdebug.listen()) and starts the debug session, arming an initial pause.
func (s *Server) Connect(ctx context.Context, addr string) error {
	if addr == "" {
		addr = DefaultAddr
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	if !s.startSession(conn) {
		_ = conn.Close()
		return net.ErrClosed
	}
	return nil
}

// ConnectRetry repeatedly attempts to connect to addr until connected,
// retryInterval passes between failures, or ctx is cancelled.
func (s *Server) ConnectRetry(ctx context.Context, addr string, retryInterval time.Duration) error {
	if addr == "" {
		addr = DefaultAddr
	}
	if retryInterval <= 0 {
		retryInterval = 50 * time.Millisecond
	}
	for {
		err := s.Connect(ctx, addr)
		if err == nil {
			return nil
		}
		if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
			return err
		}
		timer := time.NewTimer(retryInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Listen opens a TCP listener on addr and accepts one MobDebug controller
// session at a time (re-accepting after DONE or client disconnect).
func (s *Server) Listen(addr string) error {
	if addr == "" {
		addr = DefaultAddr
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return net.ErrClosed
	}
	if s.listener != nil {
		s.mu.Unlock()
		_ = ln.Close()
		return errors.New("mobdebug server already listening")
	}
	s.listener = ln
	s.wg.Add(1)
	s.mu.Unlock()

	go s.acceptLoop(ln)
	return nil
}

// Addr returns the listening TCP address, or "" if not listening.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// WaitForClient blocks until a debug controller is connected, ctx is cancelled,
// or the server is closed.
func (s *Server) WaitForClient(ctx context.Context) error {
	for {
		s.mu.Lock()
		if s.active != nil {
			s.mu.Unlock()
			return nil
		}
		if s.closed {
			s.mu.Unlock()
			return net.ErrClosed
		}
		ch := s.stateCh
		s.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Close shuts down any listener and active session, flushing buffered Hub
// events (such as a final 401 Error in Execution) before closing the socket.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ln := s.listener
	s.listener = nil
	sess := s.active
	s.outputModes = make(map[string]OutputMode)
	s.notifyStateLocked()
	s.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	if sess != nil {
		sess.closeWithDrain()
	}
	s.hub.Done()
	s.wg.Wait()
	return nil
}

func (s *Server) acceptLoop(ln net.Listener) {
	defer s.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		if !s.startSession(conn) {
			_ = conn.Close()
		}
	}
}

func (s *Server) startSession(conn net.Conn) bool {
	s.mu.Lock()
	if s.closed || s.active != nil {
		s.mu.Unlock()
		return false
	}

	// Drain any stale events left over from a prior detached run.
	for {
		select {
		case <-s.hub.Events():
		default:
			goto drained
		}
	}
drained:
	sess := &session{
		srv:        s,
		hub:        s.hub,
		conn:       conn,
		stopEvents: make(chan struct{}),
		eventsDone: make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
	sess.awaitingInitialPause.Store(true)
	s.active = sess
	s.outputModes = make(map[string]OutputMode)
	s.notifyStateLocked()
	s.wg.Add(1)
	s.mu.Unlock()

	// Arm initial StepInto pause for both wait-on-start and mid-run attach.
	s.hub.BeginSession(true)

	go sess.eventLoop()
	go sess.readLoop()
	return true
}

func (s *Server) clearActiveSession(sess *session) {
	s.mu.Lock()
	var ws []*outputWriter
	if s.active == sess {
		s.active = nil
		s.outputModes = make(map[string]OutputMode)
		ws = make([]*outputWriter, len(s.writers))
		copy(ws, s.writers)
		s.notifyStateLocked()
	}
	s.mu.Unlock()
	for _, w := range ws {
		w.reset()
	}
}

func (s *Server) registerOutputWriter(w *outputWriter) {
	s.mu.Lock()
	s.writers = append(s.writers, w)
	s.mu.Unlock()
}

func (s *Server) unregisterOutputWriter(w *outputWriter) {
	s.mu.Lock()
	for i, existing := range s.writers {
		if existing == w {
			s.writers = append(s.writers[:i], s.writers[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
}

func (s *Server) flushOutputs(sess *session) {
	s.mu.Lock()
	ws := make([]*outputWriter, len(s.writers))
	copy(ws, s.writers)
	s.mu.Unlock()
	for _, w := range ws {
		w.flush(sess)
	}
}

func (s *Server) setOutputMode(stream string, mode OutputMode) {
	s.mu.Lock()
	sess := s.active
	s.mu.Unlock()
	if mode == OutputDefault && sess != nil {
		s.flushOutputs(sess)
	}
	s.mu.Lock()
	s.outputModes[stream] = mode
	s.mu.Unlock()
}

func (s *Server) outputTarget(stream string) (OutputMode, *session) {
	s.mu.Lock()
	mode := s.outputModes[stream]
	sess := s.active
	s.mu.Unlock()
	return mode, sess
}

type session struct {
	srv  *Server
	hub  *debugger.Hub
	conn net.Conn

	writeMu sync.Mutex

	stopEventsOnce sync.Once
	stopEvents     chan struct{}
	eventsDone     chan struct{}
	doneCh         chan struct{}

	awaitingInitialPause atomic.Bool

	// pauseSeq counts pause notifications (202/203) written by eventLoop;
	// pauseSeqCh is closed and replaced on every increment. readLoop uses it
	// to order its own reply after the 202 of a pause it requested.
	pauseMu    sync.Mutex
	pauseSeq   uint64
	pauseSeqCh chan struct{}
}

func (sess *session) currentPauseSeq() (uint64, chan struct{}) {
	sess.pauseMu.Lock()
	defer sess.pauseMu.Unlock()
	if sess.pauseSeqCh == nil {
		sess.pauseSeqCh = make(chan struct{})
	}
	return sess.pauseSeq, sess.pauseSeqCh
}

func (sess *session) bumpPauseSeq() {
	sess.pauseMu.Lock()
	sess.pauseSeq++
	if sess.pauseSeqCh != nil {
		close(sess.pauseSeqCh)
	}
	sess.pauseSeqCh = make(chan struct{})
	sess.pauseMu.Unlock()
}

// activeRunning reports whether the active target is executing Lua, i.e. the
// point at which a stock MobDebug debuggee is outside its command loop and
// only peeks at the socket from its line hook.
func (sess *session) activeRunning() bool {
	if sess.awaitingInitialPause.Load() {
		return false
	}
	if _, _, ok := sess.hub.PausedLocation(0); ok {
		return false
	}
	return sess.hub.ActiveTarget() != 0
}

// pauseIfRunning reproduces what stock MobDebug does with a command that
// arrives while the debuggee runs: its line hook sees pending input, stops
// at the current line, reports "202 Paused <file> <line>" (the reply still
// owed to the earlier RUN/STEP/OVER/OUT) and only then reads and answers the
// command. It blocks until the active target pauses and its 202 has been
// written, or the session ends.
func (sess *session) pauseIfRunning() {
	if !sess.activeRunning() {
		return
	}
	seq0, _ := sess.currentPauseSeq()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-sess.stopEvents:
			cancel()
		case <-ctx.Done():
		}
	}()
	id := sess.hub.ActiveTarget()
	sess.hub.Suspend(id)
	if _, err := sess.hub.WaitPaused(ctx, id); err != nil {
		return
	}
	// The pause is on the hub's event queue; wait (briefly) for eventLoop to
	// write its 202 so the command's own reply follows it on the wire.
	timer := time.NewTimer(closeDrainTimeout)
	defer timer.Stop()
	for {
		seq, ch := sess.currentPauseSeq()
		if seq != seq0 {
			return
		}
		select {
		case <-ch:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (sess *session) stopEventPump() {
	sess.stopEventsOnce.Do(func() {
		close(sess.stopEvents)
	})
}

func (sess *session) closeWithDrain() {
	// Give buffered events (e.g. final 401 Error in Execution) a brief deadline to flush.
	_ = sess.conn.SetWriteDeadline(time.Now().Add(closeDrainTimeout))
	sess.srv.flushOutputs(sess)
	sess.stopEventPump()
	<-sess.eventsDone
	_ = sess.conn.Close()
}

func (sess *session) writeString(str string) error {
	sess.writeMu.Lock()
	defer sess.writeMu.Unlock()
	_, err := io.WriteString(sess.conn, str)
	return err
}

func (sess *session) sendOutput(stream string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	header := fmt.Sprintf("204 Output %s %d\n", stream, len(data))
	sess.writeMu.Lock()
	defer sess.writeMu.Unlock()
	if _, err := io.WriteString(sess.conn, header); err != nil {
		return err
	}
	_, err := sess.conn.Write(data)
	return err
}

func (sess *session) eventLoop() {
	defer close(sess.eventsDone)
	for {
		select {
		case ev := <-sess.hub.Events():
			sess.handleEvent(ev)
		case <-sess.stopEvents:
			for {
				select {
				case ev := <-sess.hub.Events():
					sess.handleEvent(ev)
				default:
					return
				}
			}
		}
	}
}

func (sess *session) handleEvent(ev debugger.PauseInfo) {
	switch ev.Reason {
	case debugger.StopEntry:
		// MobDebug v0.805 never emits an unsolicited 202 Paused on initial entry.
		return
	case debugger.StopBreakpoint, debugger.StopStep, debugger.StopSuspend:
		sess.srv.flushOutputs(sess)
		_ = sess.writeString(fmt.Sprintf("202 Paused %s %d\n", ev.File, ev.Line))
		sess.bumpPauseSeq()
	case debugger.StopWatch:
		sess.srv.flushOutputs(sess)
		_ = sess.writeString(fmt.Sprintf("203 Paused %s %d %d\n", ev.File, ev.Line, ev.WatchIndex))
		sess.bumpPauseSeq()
	case debugger.StopError:
		sess.srv.flushOutputs(sess)
		msg := errorMessage(ev.Error)
		_ = sess.writeString(fmt.Sprintf("401 Error in Execution %d\n%s", len(msg), msg))
	}
}

// errorMessage renders an uncaught error the way MobDebug's controller()
// reports it: tostring(err) of the Lua error value, without the "error: "
// prefix that *rt.Error.Error() adds. When the runtime's message handler has
// appended a traceback to the value (as the golua CLI does), it is kept, like
// MobDebug's err .. "\n" .. traceback.
func errorMessage(err error) string {
	if err == nil {
		return "Unknown error"
	}
	v := rt.ErrorValue(err)
	if s, ok := v.ToString(); ok {
		return s
	}
	return debugger.SafeValueDisplay(v)
}

func (sess *session) waitBrieflyForPause() {
	if !sess.awaitingInitialPause.Load() {
		return
	}
	if _, _, ok := sess.hub.PausedLocation(0); ok {
		return
	}
	if len(sess.hub.Targets()) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sess.srv.initialPauseWait())
	defer cancel()
	go func() {
		select {
		case <-sess.stopEvents:
			cancel()
		case <-ctx.Done():
		}
	}()
	_, _ = sess.hub.WaitPaused(ctx, 0)
}

func (sess *session) readLoop() {
	exitMode := false
	defer func() {
		sess.stopEventPump()
		<-sess.eventsDone
		if exitMode {
			sess.hub.Exit()
		} else {
			sess.hub.Done()
		}
		// Clear active session before closing conn so a reconnecting client
		// seeing EOF can immediately be accepted by Listen.
		sess.srv.clearActiveSession(sess)
		_ = sess.conn.Close()
		close(sess.doneCh)
		sess.srv.wg.Done()
	}()

	reader := bufio.NewReader(sess.conn)
	for {
		rawLine, err := readBoundedLine(reader, maxCommandLineBytes)
		if err != nil {
			if errors.Is(err, errLineTooLong) {
				_ = sess.writeString("400 Bad Request\n")
				return
			}
			if err == io.EOF && len(rawLine) > 0 {
				// Process final line without trailing newline if any.
			} else {
				return
			}
		}
		line := strings.TrimRight(rawLine, "\r\n")
		if line == "" {
			if err != nil {
				return
			}
			continue
		}

		m := reCommand.FindStringSubmatch(line)
		if m == nil {
			if werr := sess.writeString("400 Bad Request\n"); werr != nil {
				return
			}
			continue
		}
		cmd := m[1]

		switch cmd {
		case "SETB":
			// While the target runs, stock MobDebug applies SETB/DELB from its
			// line hook (handle_breakpoint) without replying; controllers send
			// them as asetb/adelb and never read a reply, so a stray 200 OK
			// would be taken as the end of their RUN loop.
			if !sess.handleSetB(line, sess.activeRunning()) {
				return
			}
		case "DELB":
			if !sess.handleDelB(line, sess.activeRunning()) {
				return
			}
		case "SETW":
			if !sess.handleSetW(line) {
				return
			}
		case "DELW":
			if !sess.handleDelW(line) {
				return
			}
		case "BASEDIR":
			if !sess.handleBaseDir(line) {
				return
			}
		case "RUN":
			sess.pauseIfRunning()
			sess.awaitingInitialPause.Store(false)
			if werr := sess.writeString("200 OK\n"); werr != nil {
				return
			}
			_ = sess.hub.Continue(0)
		case "STEP":
			sess.pauseIfRunning()
			sess.awaitingInitialPause.Store(false)
			if werr := sess.writeString("200 OK\n"); werr != nil {
				return
			}
			_ = sess.hub.StepInto(0)
		case "OVER":
			sess.pauseIfRunning()
			sess.waitBrieflyForPause()
			sess.awaitingInitialPause.Store(false)
			if werr := sess.writeString("200 OK\n"); werr != nil {
				return
			}
			_ = sess.hub.StepOver(0)
		case "OUT":
			sess.pauseIfRunning()
			sess.waitBrieflyForPause()
			sess.awaitingInitialPause.Store(false)
			if werr := sess.writeString("200 OK\n"); werr != nil {
				return
			}
			_ = sess.hub.StepOut(0)
		case "SUSPEND":
			// MobDebug v0.805 sends no 200 OK for SUSPEND; pausing emits 202 Paused asynchronously.
			sess.hub.Suspend(0)
		case "LOAD":
			if !sess.handleLoad(line, reader) {
				return
			}
		case "STACK":
			sess.pauseIfRunning()
			if !sess.handleStack(line) {
				return
			}
		case "EXEC":
			sess.pauseIfRunning()
			if !sess.handleExec(line) {
				return
			}
		case "OUTPUT":
			if !sess.handleOutput(line) {
				return
			}
		case "HELLO":
			if !sess.handleHello() {
				return
			}
		case "THREADS":
			if !sess.handleThreads() {
				return
			}
		case "THREAD":
			if !sess.handleThread(line) {
				return
			}
		case "DONE":
			// MobDebug v0.805 sends no 200 OK for DONE; defer detaches and closes socket.
			return
		case "EXIT":
			exitMode = true
			_ = sess.writeString("200 OK\n")
			return
		default:
			if werr := sess.writeString("400 Bad Request\n"); werr != nil {
				return
			}
		}

		if err != nil {
			return
		}
	}
}

// handleSetB applies SETB; when silent (target running) nothing is written,
// not even 400 for a malformed line, as handle_breakpoint ignores those too.
func (sess *session) handleSetB(line string, silent bool) bool {
	reply := func(s string) bool {
		if silent {
			return true
		}
		return sess.writeString(s) == nil
	}
	m := reSetDelB.FindStringSubmatch(line)
	if m == nil {
		return reply("400 Bad Request\n")
	}
	ln, err := strconv.ParseInt(m[2], 10, 32)
	if err != nil || ln <= 0 {
		return reply("400 Bad Request\n")
	}
	if err := sess.hub.SetBreakpoint(m[1], int32(ln)); err != nil {
		return reply("400 Bad Request\n")
	}
	return reply("200 OK\n")
}

// handleDelB applies DELB; see handleSetB for silent.
func (sess *session) handleDelB(line string, silent bool) bool {
	reply := func(s string) bool {
		if silent {
			return true
		}
		return sess.writeString(s) == nil
	}
	m := reSetDelB.FindStringSubmatch(line)
	if m == nil {
		return reply("400 Bad Request\n")
	}
	ln, err := strconv.ParseInt(m[2], 10, 32)
	if err != nil || ln < 0 {
		return reply("400 Bad Request\n")
	}
	if err := sess.hub.DeleteBreakpoint(m[1], int32(ln)); err != nil {
		return reply("400 Bad Request\n")
	}
	return reply("200 OK\n")
}

func (sess *session) handleSetW(line string) bool {
	m := reSetW.FindStringSubmatch(line)
	if m == nil {
		return sess.writeString("400 Bad Request\n") == nil
	}
	idx, err := sess.hub.AddWatch(m[1])
	if err != nil {
		msg := err.Error()
		return sess.writeString(fmt.Sprintf("401 Error in Expression %d\n%s", len(msg), msg)) == nil
	}
	return sess.writeString(fmt.Sprintf("200 OK %d\n", idx)) == nil
}

func (sess *session) handleDelW(line string) bool {
	m := reDelW.FindStringSubmatch(line)
	if m == nil {
		return sess.writeString("400 Bad Request\n") == nil
	}
	idx, err := strconv.Atoi(m[1])
	if err != nil || idx <= 0 {
		return sess.writeString("400 Bad Request\n") == nil
	}
	if err := sess.hub.RemoveWatch(idx); err != nil {
		return sess.writeString("400 Bad Request\n") == nil
	}
	return sess.writeString("200 OK\n") == nil
}

func (sess *session) handleBaseDir(line string) bool {
	m := reBaseDir.FindStringSubmatch(line)
	if m == nil {
		return sess.writeString("400 Bad Request\n") == nil
	}
	sess.hub.SetBaseDir(m[1])
	return sess.writeString("200 OK\n") == nil
}

func (sess *session) handleLoad(line string, reader *bufio.Reader) bool {
	m := reLoad.FindStringSubmatch(line)
	if m == nil {
		return sess.writeString("400 Bad Request\n") == nil
	}
	size, err := strconv.Atoi(m[1])
	if err != nil || size < 0 {
		return sess.writeString("400 Bad Request\n") == nil
	}
	if size > 0 {
		if _, err := io.CopyN(io.Discard, reader, int64(size)); err != nil {
			return false
		}
	}
	sess.waitBrieflyForPause()
	if file, ln, ok := sess.hub.PausedLocation(0); ok && file != "" {
		return sess.writeString(fmt.Sprintf("201 Started %s %d\n", file, ln)) == nil
	}
	return sess.writeString("200 OK 0\n") == nil
}

func (sess *session) handleStack(line string) bool {
	sess.waitBrieflyForPause()
	frames, err := sess.hub.Stack(0)
	if err != nil && !errors.Is(err, debugger.ErrNotPaused) && !errors.Is(err, debugger.ErrTargetNotFound) {
		msg := err.Error()
		return sess.writeString(fmt.Sprintf("401 Error in Execution %d\n%s", len(msg), msg)) == nil
	}

	opts, set := ParseParams(line, DefaultDumpOptions())
	if !set["nocode"] {
		opts.NoCode = true
	}
	if !set["sparse"] {
		opts.Sparse = false
	}
	// MobDebug adds 4 levels for the frame/locals/upvalues wrapping to any
	// numeric maxlevel, 0 included.
	if set["maxlevel"] {
		opts.MaxLevel += 4
	}

	stackVal := buildStackValue(frames)
	payload := Dump(stackVal, opts)
	return sess.writeString("200 OK " + payload + "\n") == nil
}

func buildStackValue(frames []debugger.FrameInfo) rt.Value {
	if len(frames) == 0 {
		return rt.TableValue(rt.NewTable())
	}
	frameVals := make([]rt.Value, len(frames))
	for i, f := range frames {
		var nameVal rt.Value
		if f.Name == "" || f.What == "main" || f.Name == "<main chunk>" {
			nameVal = rt.NilValue
		} else {
			nameVal = rt.StringValue(f.Name)
		}
		infoTbl := rt.NewTableFromSlice([]rt.Value{
			nameVal,
			rt.StringValue(f.File),
			rt.IntValue(int64(f.LineDefined)),
			rt.IntValue(int64(f.CurrentLine)),
			rt.StringValue(f.What),
			rt.StringValue(f.NameWhat),
			rt.StringValue(f.ShortSource),
		})

		localsTbl := rt.NewTable()
		for _, v := range f.Locals {
			entry := rt.NewTableFromSlice([]rt.Value{v.Value, rt.StringValue(v.Display)})
			localsTbl.Set(rt.StringValue(v.Name), rt.TableValue(entry))
		}

		upsTbl := rt.NewTable()
		for _, v := range f.Upvalues {
			entry := rt.NewTableFromSlice([]rt.Value{v.Value, rt.StringValue(v.Display)})
			upsTbl.Set(rt.StringValue(v.Name), rt.TableValue(entry))
		}

		frameEntry := rt.NewTableFromSlice([]rt.Value{
			rt.TableValue(infoTbl),
			rt.TableValue(localsTbl),
			rt.TableValue(upsTbl),
		})
		frameVals[i] = rt.TableValue(frameEntry)
	}
	return rt.TableValue(rt.NewTableFromSlice(frameVals))
}

func (sess *session) handleExec(line string) bool {
	m := reExec.FindStringSubmatch(line)
	if m == nil {
		return sess.writeString("400 Bad Request\n") == nil
	}
	chunk := m[1]
	// Convert MobDebug safe whitespace (\r?\012) back to newlines.
	chunk = strings.ReplaceAll(chunk, "\r\x0c", "\n")
	chunk = strings.ReplaceAll(chunk, "\x0c", "\n")

	opts, set := ParseParams(line, DefaultLineOptions())
	if !set["nocode"] {
		opts.NoCode = true
	}
	if !set["comment"] {
		opts.Comment = 1
	}

	sess.waitBrieflyForPause()
	results, err := sess.hub.Eval(0, chunk, opts.StackLevel)
	if err != nil {
		msg := err.Error()
		return sess.writeString(fmt.Sprintf("401 Error in Expression %d\n%s", len(msg), msg)) == nil
	}

	strVals := make([]rt.Value, len(results))
	for i, v := range results {
		strVals[i] = rt.StringValue(Line(v, opts))
	}
	dumpOpts := DefaultDumpOptions()
	dumpOpts.Sparse = false
	var arrVal rt.Value
	if len(strVals) == 0 {
		arrVal = rt.TableValue(rt.NewTable())
	} else {
		arrVal = rt.TableValue(rt.NewTableFromSlice(strVals))
	}
	payload := Dump(arrVal, dumpOpts)
	return sess.writeString(fmt.Sprintf("200 OK %d\n%s", len(payload), payload)) == nil
}

func (sess *session) handleOutput(line string) bool {
	m := reOutput.FindStringSubmatch(line)
	if m == nil || m[1] != "stdout" {
		return sess.writeString("400 Bad Request\n") == nil
	}
	var mode OutputMode
	switch m[2] {
	case "d":
		mode = OutputDefault
	case "c":
		mode = OutputCopy
	case "r":
		mode = OutputRedirect
	default:
		return sess.writeString("400 Bad Request\n") == nil
	}
	sess.srv.setOutputMode(m[1], mode)
	return sess.writeString("200 OK\n") == nil
}

func (sess *session) handleHello() bool {
	caps := rt.NewTable()
	caps.Set(rt.StringValue("locals"), rt.BoolValue(sess.hub.HasLocals()))
	caps.Set(rt.StringValue("threads"), rt.BoolValue(true))

	tbl := rt.NewTable()
	tbl.Set(rt.StringValue("capabilities"), rt.TableValue(caps))
	tbl.Set(rt.StringValue("lua"), rt.StringValue("5.5"))
	tbl.Set(rt.StringValue("protocol"), rt.StringValue("mobdebug"))
	tbl.Set(rt.StringValue("server"), rt.StringValue("golua"))
	tbl.Set(rt.StringValue("version"), rt.StringValue("0.805"))

	opts := DefaultDumpOptions()
	opts.Sparse = false
	opts.SortKeys = true
	payload := Dump(rt.TableValue(tbl), opts)
	return sess.writeString("200 OK " + payload + "\n") == nil
}

func (sess *session) handleThreads() bool {
	targets := sess.hub.Targets()
	var arrVal rt.Value
	if len(targets) == 0 {
		arrVal = rt.TableValue(rt.NewTable())
	} else {
		vals := make([]rt.Value, len(targets))
		for i, t := range targets {
			entry := rt.NewTable()
			entry.Set(rt.StringValue("active"), rt.BoolValue(t.Active))
			entry.Set(rt.StringValue("file"), rt.StringValue(t.File))
			entry.Set(rt.StringValue("id"), rt.IntValue(int64(t.ID)))
			entry.Set(rt.StringValue("line"), rt.IntValue(int64(t.Line)))
			entry.Set(rt.StringValue("name"), rt.StringValue(t.Name))
			entry.Set(rt.StringValue("status"), rt.StringValue(string(t.Status)))
			vals[i] = rt.TableValue(entry)
		}
		arrVal = rt.TableValue(rt.NewTableFromSlice(vals))
	}

	opts := DefaultDumpOptions()
	opts.Sparse = false
	opts.SortKeys = true
	payload := Dump(arrVal, opts)
	return sess.writeString("200 OK " + payload + "\n") == nil
}

func (sess *session) handleThread(line string) bool {
	m := reThread.FindStringSubmatch(line)
	if m == nil {
		return sess.writeString("400 Bad Request\n") == nil
	}
	arg := strings.TrimSpace(m[1])
	if arg == "" {
		return sess.writeString("400 Bad Request\n") == nil
	}
	if id, err := strconv.ParseUint(arg, 10, 64); err == nil && id > 0 {
		if err := sess.hub.SelectTarget(debugger.TargetID(id)); err == nil {
			return sess.writeString("200 OK\n") == nil
		}
	}
	if _, err := sess.hub.SelectTargetByName(arg); err == nil {
		return sess.writeString("200 OK\n") == nil
	}
	return sess.writeString("400 Bad Request\n") == nil
}
