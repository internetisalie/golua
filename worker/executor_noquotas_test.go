//go:build noquotas

package worker

import (
	"context"
	"errors"
	"testing"

	rt "github.com/internetisalie/golua/runtime"
)

func TestExecutorRequiresQuotas(t *testing.T) {
	cfg := Config{Install: func(context.Context, *rt.Runtime) error {
		t.Fatal("installed bindings without quotas")
		return nil
	}}
	if e, err := New(cfg); e != nil || !errors.Is(err, rt.ErrContextUnsupported) {
		t.Fatalf("New: %v, %v", e, err)
	}
	e := &Executor{cfg: cfg}
	if v, err := e.Run(t.Context(), Call{}); v != nil || !errors.Is(err, rt.ErrContextUnsupported) {
		t.Fatalf("Run: %v, %v", v, err)
	}
	if v, err := e.runPrepared(t.Context(), Call{}); v != nil || !errors.Is(err, rt.ErrContextUnsupported) {
		t.Fatalf("runPrepared: %v, %v", v, err)
	}
}
