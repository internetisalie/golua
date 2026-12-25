package runtime

import (
	"os"
	"strings"
	"testing"

	"github.com/internetisalie/golua/scanner"
)

func TestRuntime_CompileAndLoadLuaChunkOrExp(t *testing.T) {
	r := New(os.Stdout)
	type args struct {
		name           string
		source         []byte
		scannerOptions []scanner.Option
	}
	tests := []struct {
		name              string
		args              args
		wantErr           bool
		wantUnexpectedEOF bool
	}{
		{
			name: "a valid expresssion",
			args: args{
				name:   "exp",
				source: []byte("1+1"),
			},
		},
		{
			name: "a valid chunk",
			args: args{
				name:   "chunk",
				source: []byte("f()\nprint('hello')"),
			},
		},
		{
			name: "invalid chunk containing expression",
			args: args{
				name:   "nogood",
				source: []byte("x+2\nprint(z)"),
			},
			wantErr: true,
		},
		{
			name: "unfinished expresssion",
			args: args{
				name:   "uexp",
				source: []byte("x+4-"),
			},
			wantErr:           true,
			wantUnexpectedEOF: true,
		},
		{
			name: "unfinished statement",
			args: args{
				name:   "ustat",
				source: []byte("do a = 2"),
			},
			wantErr:           true,
			wantUnexpectedEOF: true,
		},
		// TODO: Add test cases.
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := r.CompileAndLoadLuaChunkOrExp(tt.args.name, tt.args.source, NilValue, tt.args.scannerOptions...)
			if (err != nil) != tt.wantErr {
				t.Errorf("Runtime.CompileLuaChunkOrExp() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantUnexpectedEOF && !ErrorIsUnexpectedEOF(err) {
				t.Errorf("Runtime.CompileLuaChunkOrExp() IsUnexpectedEOF = %v, want %v", err, tt.wantUnexpectedEOF)
			}
		})
	}
}

// TestSetIndexNoNewIndex tests setting new indices of values without
// a __newindex metamethod.
func TestSetIndexNoNewIndex(t *testing.T) {
	r := New(os.Stdout)
	intValue := IntValue(42)
	meta := NewTable()
	udValue := UserDataValue(NewUserData([]int{}, meta))
	if err := SetIndex(r.MainThread(), intValue, intValue, intValue); err == nil {
		t.Error("expected error indexing int value")
	}
	if err := SetIndex(r.MainThread(), udValue, intValue, intValue); err == nil {
		t.Error("expected error indexing userdata value")
	}
}

func TestRuntime_CompileUnterminatedStringWithCR(t *testing.T) {
	r := New(os.Stdout)
	for _, src := range []string{"\"\r", "\"abc\r", "x = \"\r\"\r"} {
		_, err := r.CompileAndLoadLuaChunk("x", []byte(src), TableValue(r.GlobalEnv()))
		if err == nil {
			t.Fatalf("%q: expected a syntax error", src)
		}
		if msg := err.Error(); strings.Contains(msg, "PANIC") {
			t.Errorf("%q: Error() panicked: %s", src, msg)
		}
	}
}

func TestCompileFailurePreservesMemoryCharge(t *testing.T) {
	if !QuotasAvailable {
		t.Skip("memory accounting disabled")
	}
	r := New(os.Stdout)
	defer r.Close(nil)
	_, err := r.MainThread().CallContext(RuntimeContextDef{
		HardLimits: RuntimeResources{Memory: 64 << 10},
	}, func() error {
		// Keep an unrelated allocation live. A second release of the AST
		// can silently refund this allocation instead of causing a panic.
		r.RequireBytes(128)
		// Fail in the parser, AST compiler and register allocator in turn.
		many := "return function(" + strings.Repeat("x,", 300) + "y) return y end"
		for _, src := range []string{"local =", "goto missing", many, "return 42"} {
			_, size, err := r.CompileLuaChunk("worker", []byte(src))
			if (err == nil) != (src == "return 42") {
				t.Fatalf("compiling %q: %v", src, err)
			}
			r.ReleaseMem(size)
			if got := r.UsedResources().Memory; got != 128 {
				t.Fatalf("after compiling %q: charged %d bytes, want 128", src, got)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
