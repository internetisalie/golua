package runtime

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/internetisalie/golua/code"
)

// Finding #10 & #11: verify() rejects mismatched lines/ParamNames lengths,
// UnmarshalConst round-trips ParamNames in v17, and truncated/malicious
// huge-length headers fail without OOM even when budget == 0.
func TestHardeningVerifyAndUnmarshalBounds(t *testing.T) {
	// 1. verify() rejects mismatched lines length.
	badLines := &Code{
		code:  []code.Opcode{0, 0},
		lines: []int32{1}, // len 1 != len(code) 2
	}
	if err := badLines.verify(); err == nil {
		t.Fatal("expected verify() error for mismatched lines length")
	}

	// 2. verify() rejects mismatched ParamNames length.
	badParams := &Code{
		code:       []code.Opcode{0},
		ParamCount: 2,
		debug:      &codeDebug{paramNames: []string{"a"}}, // len 1 != ParamCount 2
	}
	if err := badParams.verify(); err == nil {
		t.Fatal("expected verify() error for mismatched ParamNames length")
	}

	// 3. Round-trip compiled Code with ParamNames through MarshalConst / UnmarshalConst.
	r := New(nil, WithDebugInfo())
	clos, err := r.CompileAndLoadLuaChunk("@rt.lua", []byte(`local function f(p1, p2) return 1 end; return f`), TableValue(r.GlobalEnv()))
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var buf bytes.Buffer
	if _, err := MarshalConst(&buf, CodeValue(r.RefactorCodeConsts(clos.Code)), 0); err != nil {
		t.Fatalf("MarshalConst: %v", err)
	}
	unmVal, _, err := UnmarshalConst(bytes.NewReader(buf.Bytes()), 0)
	if err != nil {
		t.Fatalf("UnmarshalConst: %v", err)
	}
	uc := unmVal.AsCode()
	var fnCode *Code
	for _, k := range uc.consts {
		if k.Type() == CodeType {
			fnCode = k.AsCode()
			break
		}
	}
	if fnCode == nil {
		t.Fatal("nested function Code constant not found after unmarshal")
	}
	if pn := fnCode.ParamNames(); len(pn) != 2 || pn[0] != "p1" || pn[1] != "p2" {
		t.Fatalf("unmarshaled ParamNames = %v, want [p1 p2]", pn)
	}

	// 4. Malicious truncated payloads claiming huge lengths must error without OOM when budget == 0.
	t.Run("huge_string", func(t *testing.T) {
		var b bytes.Buffer
		_ = binary.Write(&b, binary.LittleEndian, uint16(marshalFormat))
		b.WriteByte(byte(StringType))
		_ = binary.Write(&b, binary.LittleEndian, int64(1<<30)) // 1 GiB claim, 0 bytes follow
		if _, _, err := UnmarshalConst(&b, 0); err == nil {
			t.Fatal("expected error for truncated huge string")
		}
	})

	t.Run("negative_string", func(t *testing.T) {
		var b bytes.Buffer
		_ = binary.Write(&b, binary.LittleEndian, uint16(marshalFormat))
		b.WriteByte(byte(StringType))
		_ = binary.Write(&b, binary.LittleEndian, int64(-5))
		if _, _, err := UnmarshalConst(&b, 0); err == nil {
			t.Fatal("expected error for negative string length")
		}
	})

	t.Run("huge_code_slice", func(t *testing.T) {
		var b bytes.Buffer
		_ = binary.Write(&b, binary.LittleEndian, uint16(marshalFormat))
		b.WriteByte(byte(CodeType))
		// Source string ""
		_ = binary.Write(&b, binary.LittleEndian, int64(0))
		// Name string ""
		_ = binary.Write(&b, binary.LittleEndian, int64(0))
		// Huge code length (1 GiB worth of opcodes), truncated immediately
		_ = binary.Write(&b, binary.LittleEndian, int64(1<<28))
		if _, _, err := UnmarshalConst(&b, 0); err == nil {
			t.Fatal("expected error for truncated huge code slice")
		}
	})
}
