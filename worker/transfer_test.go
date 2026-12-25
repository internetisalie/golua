//go:build !noquotas

package worker

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"

	rt "github.com/internetisalie/golua/runtime"
)

const echoModule = `return function(x) return x end`

func TestWorkerTransferRoundTrip(t *testing.T) {
	e := testExecutor(t, Config{})
	for _, input := range []any{
		nil, true, int64(math.MinInt64), int64(math.MaxInt64), 1.0, "\xff\x00",
		map[string]any{"a": []any{int64(1), 2.5, false}, "\xff": map[string]any{}},
	} {
		v, err := e.Run(t.Context(), Call{Source: []byte(echoModule), Input: input})
		if err != nil || !reflect.DeepEqual(input, v) {
			t.Errorf("input %#v: got %#v, %v", input, v, err)
		}
	}
	v, err := e.Run(t.Context(), Call{Source: []byte(echoModule), Input: []any{}})
	if err != nil || !reflect.DeepEqual(v, map[string]any{}) {
		t.Fatalf("empty table: got %#v, %v", v, err)
	}
}

func TestWorkerFreeze(t *testing.T) {
	e := testExecutor(t, Config{})
	child := map[string]any{"name": "original"}
	input := []any{child, child}
	source := []byte(`return function(x) x[1].name = "changed"; return x[2].name end`)
	call, err := e.prepare(t.Context(), Call{Source: source, Input: input})
	if err != nil {
		t.Fatal(err)
	}
	source[0] = '!'
	child["name"] = "outside"
	input[1] = nil
	v, err := e.runPrepared(t.Context(), call)
	if err != nil || v != "original" {
		t.Fatalf("frozen call: got %#v, %v", v, err)
	}
	// Different subslices can share their first element without a cycle.
	s := []any{true, nil}
	s[1] = s[:1]
	if _, err := e.prepare(t.Context(), Call{Input: s}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerRejectInputBeforeInstall(t *testing.T) {
	e := testExecutor(t, Config{
		Input: TransferLimits{Depth: 2},
		Install: func(context.Context, *rt.Runtime) error {
			t.Error("invalid input reached Install")
			return nil
		},
	})
	record := map[string]any{}
	record["self"] = record
	list := make([]any, 1)
	list[0] = list
	for i, input := range []any{
		record, list, []any{nil}, map[string]any{"a": nil}, []any{[]any{[]any{}}},
		42, []int64{1}, math.NaN(), math.Inf(1), func() {}, rt.IntValue(1),
		make([]any, 65536), strings.Repeat("x", 65536),
	} {
		t.Run("invalid", func(t *testing.T) {
			t.Logf("input %d (%T)", i, input)
			expectRunError(t, e, t.Context(), Call{Input: input}, ErrInput)
		})
	}
	for _, c := range []Call{
		{ID: strings.Repeat("x", 1025)}, {Name: strings.Repeat("x", 1025)},
		{Source: make([]byte, 65537)},
	} {
		expectRunError(t, e, t.Context(), c, ErrInput)
	}
}

func TestWorkerRejectOutput(t *testing.T) {
	e := testExecutor(t, Config{
		Output: TransferLimits{Depth: 2},
		Install: func(_ context.Context, r *rt.Runtime) error {
			table := r.NewTable()
			table.SetMetatable(r.NewTable())
			r.SetEnv(r.GlobalEnv(), "meta", rt.TableValue(table))
			r.SetEnv(r.GlobalEnv(), "thread", rt.ThreadValue(r.MainThread()))
			r.SetEnv(r.GlobalEnv(), "userdata", r.NewUserDataValue(true, nil))
			return nil
		},
	})
	for _, body := range []string{
		`local t = {}; t[1] = t; return t`, `return {{{}}}`,
		`return {1, [3]=true}`, `return {[9223372036854775807]=true}`,
		`return {[0]=1}`, `return {[false]=true}`, `return {1, x=1}`,
		`return 0/0`, `return 1/0`, `return function() end`,
		`return meta`, `return thread`, `return userdata`,
	} {
		t.Run(body, func(t *testing.T) {
			c := Call{Source: []byte("return function() " + body + " end")}
			expectRunError(t, e, t.Context(), c, ErrOutput)
		})
	}
}

func TestWorkerTransferBudget(t *testing.T) {
	// Root list, two copies of the record, two strings, two keys.
	const size = 5*32 + 2*(len("key")+len("abc"))
	child := map[string]any{"key": "abc"}
	c := Call{Source: []byte(echoModule), Input: []any{child, child}}
	exact := TransferLimits{Bytes: size, Depth: 2}
	short := TransferLimits{Bytes: size - 1, Depth: 2}
	e := testExecutor(t, Config{Input: exact, Output: exact, MaxSource: len(c.Source)})
	v, err := e.Run(t.Context(), c)
	if err != nil || !reflect.DeepEqual(v, c.Input) {
		t.Fatalf("exact budget: got %#v, %v", v, err)
	}
	expectRunError(t, testExecutor(t, Config{Input: short}), t.Context(), c, ErrInput)
	expectRunError(t, testExecutor(t, Config{MaxSource: len(c.Source) - 1}), t.Context(), c, ErrInput)
	shared := Call{Source: []byte(`return function() local t = {key="abc"}; return {t,t} end`)}
	expectRunError(t, testExecutor(t, Config{Output: short}), t.Context(), shared, ErrOutput)
	v, err = testExecutor(t, Config{Output: exact}).Run(t.Context(), shared)
	if err != nil || !reflect.DeepEqual(v, c.Input) {
		t.Fatalf("repeated output: got %#v, %v", v, err)
	}
	items := v.([]any)
	items[0].(map[string]any)["key"] = "new"
	if items[1].(map[string]any)["key"] != "abc" {
		t.Error("output records alias")
	}
}
