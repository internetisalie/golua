package runtime

import (
	"bytes"
	"testing"

	"github.com/internetisalie/golua/code"
)

func TestVerifyCodeLocals(t *testing.T) {
	base := func() *Code {
		return &Code{
			code:     []code.Opcode{code.Call(r0)},
			lines:    []int32{1},
			RegCount: 4,
		}
	}

	// Valid locals must pass verification.
	valid := base()
	valid.debug = &codeDebug{locals: []code.LocalVar{
		{Name: "a", Reg: 1, StartPC: 0, EndPC: 1},
		{Name: "b", Reg: 3, StartPC: 0, EndPC: 1, IsBox: true},
	}}
	if err := valid.verify(); err != nil {
		t.Fatalf("expected valid Code.Locals to verify, got %v", err)
	}

	cases := []struct {
		name string
		lv   code.LocalVar
	}{
		{"reg_zero", code.LocalVar{Name: "x", Reg: 0, StartPC: 0, EndPC: 1}},
		{"reg_oob", code.LocalVar{Name: "x", Reg: 4, StartPC: 0, EndPC: 1}},
		{"neg_start", code.LocalVar{Name: "x", Reg: 1, StartPC: -1, EndPC: 1}},
		{"end_before_start", code.LocalVar{Name: "x", Reg: 1, StartPC: 1, EndPC: 0}},
		{"end_oob", code.LocalVar{Name: "x", Reg: 1, StartPC: 0, EndPC: 2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			c.debug = &codeDebug{locals: []code.LocalVar{tc.lv}}
			if err := c.verify(); err == nil {
				t.Fatalf("expected verify error for %s (%+v), got nil", tc.name, tc.lv)
			}
		})
	}
}

func TestUnmarshalNegativeLocalCountRejected(t *testing.T) {
	// Marshal a minimal valid Code, then overwrite the trailing int64(0) local count with -1.
	c := &Code{
		source:   "@t.lua",
		name:     "t",
		code:     []code.Opcode{0},
		lines:    []int32{1},
		RegCount: 2,
	}
	var buf bytes.Buffer
	if _, err := MarshalConst(&buf, CodeValue(c), 0); err != nil {
		t.Fatalf("MarshalConst: %v", err)
	}
	raw := buf.Bytes()
	if len(raw) < 8 {
		t.Fatalf("unexpected short marshalled buffer: %d", len(raw))
	}
	// Last 8 bytes are int64(len(c.Locals)) == 0; overwrite with -1 (0xff * 8).
	for i := len(raw) - 8; i < len(raw); i++ {
		raw[i] = 0xff
	}
	if _, _, err := UnmarshalConst(bytes.NewReader(raw), 0); err == nil {
		t.Fatalf("expected UnmarshalConst to reject negative local count")
	}
}
