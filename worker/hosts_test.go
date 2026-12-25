//go:build !noquotas

package worker_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	rt "github.com/internetisalie/golua/runtime"
	"github.com/internetisalie/golua/worker"
)

// Two hosts install different implementations of the same service. Only the
// synchronous host uses HTTP, and its URL is fixed by the host.
func reportExecutor(t *testing.T, read func(context.Context) (string, error)) *worker.Executor {
	t.Helper()
	e, err := worker.New(worker.Config{Install: func(ctx context.Context, r *rt.Runtime) error {
		f := r.SetEnvGoFunc(r.GlobalEnv(), "read", func(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
			s, err := read(ctx)
			if err != nil {
				return nil, err
			}
			r.RequireBytes(len(s))
			return c.PushingNext1(r, rt.StringValue(s)), nil
		}, 0, false)
		rt.SolemnlyDeclareCompliance(rt.ComplyCpuSafe|rt.ComplyMemSafe|rt.ComplyTimeSafe|rt.ComplyIoSafe, f)
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestIndependentHostsCancelDuringBodyRead(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	disconnected := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(disconnected)
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	turn, cancel := context.WithCancel(ctx)
	defer cancel()
	reading := make(chan struct{})
	agent := reportExecutor(t, func(ctx context.Context) (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			return "", err
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		var first [7]byte
		if _, err = io.ReadFull(resp.Body, first[:]); err != nil {
			return "", err
		}
		close(reading)
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return string(body), err
	})
	desktop := reportExecutor(t, func(context.Context) (string, error) { return "local", nil })
	q, err := desktop.Queue(2)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		q.Close()
		if err := q.Wait(ctx); err != nil {
			t.Error(err)
		}
	}()
	await := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	call := worker.Call{ID: "report", Source: []byte(`return function() return read() end`)}
	result := make(chan error, 1)
	go func() {
		_, err := agent.Run(turn, call)
		result <- err
	}()
	await(reading)
	stale, err := q.Submit(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	await(q.Ready())
	stale.Cancel() // Unload after completion, before owner delivery.
	cancel()
	await(disconnected)
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal("turn did not return cancellation:", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if out, ok := q.Next(); !ok || out.Job != stale || out.Value != nil || !errors.Is(out.Err, context.Canceled) {
		t.Fatalf("stale result: %+v", out)
	}
	fresh, err := q.Submit(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	await(q.Ready())
	if out, ok := q.Next(); !ok || out.Job != fresh || out.Err != nil || out.Value != "local" {
		t.Fatalf("other host: %+v", out)
	}
}
