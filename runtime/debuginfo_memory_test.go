//go:build !noquotas

package runtime

import (
	"io"
	"testing"
	"unsafe"
)

// Without debug info, what debugging support costs must not be charged to
// memory quotas: a Code is charged for every function loaded and a Thread
// for every coroutine, so their sizes are pinned (on 64-bit platforms) to
// what they were before the Debugger seam and local variable metadata.
func TestDebugSupportStructSizes(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("sizes pinned for 64-bit platforms")
	}
	if got := unsafe.Sizeof(Code{}); got != 208 {
		t.Errorf("Code is %d bytes, want 208: keep debug-only data behind Code.debug", got)
	}
	if got := unsafe.Sizeof(Thread{}); got != 240 {
		t.Errorf("Thread is %d bytes, want 240: keep Debugger state out of Thread", got)
	}
}

// chargedLoad returns the memory charged for compiling and loading src.
func chargedLoad(t *testing.T, debugInfo bool, src string) (uint64, *Closure) {
	t.Helper()
	r := New(io.Discard)
	defer r.Close(nil)
	r.SetDebugInfo(debugInfo)
	r.PushContext(RuntimeContextDef{HardLimits: RuntimeResources{Memory: 1 << 30}})
	defer r.PopContext()
	clos, err := r.CompileAndLoadLuaChunk("mem", []byte(src), TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatal(err)
	}
	return r.UsedResources().Memory, clos
}

// Local variable metadata is only built, kept and charged with debug info.
func TestLocalsChargedOnlyWithDebugInfo(t *testing.T) {
	const src = `local a, b = 1, 2
local function g(x, y) local z = x + y return z end
return g(a, b)`
	off, clos := chargedLoad(t, false, src)
	codes := []*Code{clos.Code}
	for _, k := range clos.Code.consts {
		if c, ok := k.TryCode(); ok {
			codes = append(codes, c)
		}
	}
	if len(codes) < 2 {
		t.Fatalf("found %d functions, want 2", len(codes))
	}
	for _, c := range codes {
		if c.debug != nil {
			t.Errorf("%s: has local variable metadata without debug info: %+v", c.name, *c.debug)
		}
	}
	on, _ := chargedLoad(t, true, src)
	if on <= off {
		t.Errorf("charged %d bytes with debug info, %d without: want more with it", on, off)
	}
}
