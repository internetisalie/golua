//go:build noquotas
// +build noquotas

package runtime

import (
	"context"
	"errors"
	"io"
	"testing"
)

func TestCallWithContextUnsupported(t *testing.T) {
	r := New(io.Discard)
	defer r.Close(nil)
	th := r.MainThread()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, signal := range []context.Context{context.Background(), ctx} {
		got, err := th.CallWithContext(signal, RuntimeContextDef{}, func() error {
			t.Fatal("ran callback without cancellation support")
			return nil
		})
		if got != nil || !errors.Is(err, ErrContextUnsupported) {
			t.Fatalf("got %v, %v; want unsupported", got, err)
		}
	}
	ran := false
	_, err := th.CallContext(RuntimeContextDef{}, func() error { ran = true; return nil })
	if !ran || err != nil {
		t.Fatalf("legacy CallContext: ran=%v err=%v", ran, err)
	}
}

func Test_runtimeContextManager_RuntimeContext(t *testing.T) {
	var m runtimeContextManager
	if m.HardLimits() != (RuntimeResources{}) {
		t.Fail()
	}
	if m.SoftLimits() != (RuntimeResources{}) {
		t.Fail()
	}
	if m.UsedResources() != (RuntimeResources{}) {
		t.Fail()
	}
	if m.Status() != StatusLive {
		t.Fail()
	}
	if m.RequiredFlags() != 0 {
		t.Fail()
	}
	if m.CheckRequiredFlags(0) != nil {
		t.Fail()
	}
	if m.Parent() != nil {
		t.Fail()
	}
	if m.Due() {
		t.Fail()
	}
	if m.RuntimeContext() != &m {
		t.Fail()
	}
	m2 := m
	m2.SetStopLevel(HardStop | SoftStop)
	if m.Status() != m2.Status() {
		t.Fail()
	}
}

func Test_runtimeContextManager_TerminateContext(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Error("No panic")
		}
	}()
	var m runtimeContextManager
	m.TerminateContext("foo")
}

func Test_runtimeContextManager_UnusedResources(t *testing.T) {
	var m runtimeContextManager
	if m.UnusedMem() != 0 {
		t.Fail()
	}
	if m.UnusedCPU() != 0 {
		t.Fail()
	}
}
