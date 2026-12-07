package mobdebug

import (
	"bytes"
	"io"
	"os"
	"sync"

	rt "github.com/internetisalie/golua/runtime"
)

// OutputMode controls MobDebug OUTPUT stream redirection.
type OutputMode int

const (
	// OutputDefault writes directly to the underlying writer without sending 204 Output.
	OutputDefault OutputMode = iota
	// OutputCopy writes to the underlying writer and copies chunks to the controller.
	OutputCopy
	// OutputRedirect sends chunks only to the controller (suppressing the underlying writer).
	OutputRedirect
)

const maxPendingOutputBytes = 4096

type outputWriter struct {
	srv    *Server
	stream string
	orig   io.Writer

	mu      sync.Mutex
	pending []byte
}

// OutputWriter returns an io.Writer that forwards writes according to the
// Server's active MobDebug OUTPUT mode for stream (e.g. "stdout").
func (s *Server) OutputWriter(stream string, orig io.Writer) io.Writer {
	if orig == nil {
		orig = io.Discard
	}
	if ow, ok := orig.(*outputWriter); ok && ow.srv == s && ow.stream == stream {
		return ow
	}
	ow := &outputWriter{
		srv:    s,
		stream: stream,
		orig:   orig,
	}
	s.registerOutputWriter(ow)
	return ow
}

// UnregisterOutputWriter removes a writer returned by OutputWriter from the
// Server's active writer list and clears any buffered bytes.
func (s *Server) UnregisterOutputWriter(w io.Writer) {
	if ow, ok := w.(*outputWriter); ok && ow.srv == s {
		ow.reset()
		s.unregisterOutputWriter(ow)
	}
}

// WrapStdout installs a MobDebug stdout interceptor on r and returns a cleanup
// function that restores r.Stdout and unregisters the interceptor from s.
// Call after lib.LoadAll(r) so r.Stdout is populated.
func (s *Server) WrapStdout(r *rt.Runtime) func() {
	if r == nil {
		return func() {}
	}
	orig := r.Stdout
	if orig == nil {
		orig = os.Stdout
	}
	wrapped := s.OutputWriter("stdout", orig)
	r.Stdout = wrapped
	var once sync.Once
	return func() {
		once.Do(func() {
			if r.Stdout == wrapped {
				r.Stdout = orig
			}
			s.UnregisterOutputWriter(wrapped)
		})
	}
}

func (w *outputWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	mode, sess := w.srv.outputTarget(w.stream)
	if mode == OutputDefault || sess == nil {
		return w.orig.Write(p)
	}
	var n int
	var err error
	if mode == OutputCopy {
		n, err = w.orig.Write(p)
	} else {
		n = len(p)
	}

	// Line-buffer chunks and hold w.mu across sendOutput so concurrent Write
	// and flush calls emit 204 Output frames strictly in order.
	w.mu.Lock()
	w.pending = append(w.pending, p...)
	var toSend []byte
	if idx := bytes.LastIndexByte(w.pending, '\n'); idx >= 0 {
		toSend = make([]byte, idx+1)
		copy(toSend, w.pending[:idx+1])
		w.pending = append(w.pending[:0], w.pending[idx+1:]...)
	} else if len(w.pending) >= maxPendingOutputBytes {
		toSend = make([]byte, len(w.pending))
		copy(toSend, w.pending)
		w.pending = w.pending[:0]
	}
	if len(toSend) > 0 {
		_ = sess.sendOutput(w.stream, toSend)
	}
	w.mu.Unlock()
	return n, err
}

func (w *outputWriter) flush(sess *session) {
	w.mu.Lock()
	if len(w.pending) == 0 {
		w.mu.Unlock()
		return
	}
	toSend := make([]byte, len(w.pending))
	copy(toSend, w.pending)
	w.pending = w.pending[:0]
	if sess != nil {
		_ = sess.sendOutput(w.stream, toSend)
	}
	w.mu.Unlock()
}

func (w *outputWriter) reset() {
	w.mu.Lock()
	w.pending = w.pending[:0]
	w.mu.Unlock()
}
