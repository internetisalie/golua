package worker

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"reflect"
	"strings"

	rt "github.com/internetisalie/golua/runtime"
)

// Value is nil (only at the top level), bool, int64, finite float64, string,
// []any or map[string]any. Strings and record keys are byte strings. Containers
// are copied by value, including repeated references. Cycles are invalid.
// Lua tables must be dense 1-based lists or string-keyed records without a
// metatable. An empty table, including a returned empty list, becomes a record.
type Value = any

// TransferLimits bounds one copy. Bytes charges 32 per value (including
// the root and each entry), plus the lengths of strings and record keys.
// Depth counts enclosing containers, including the current container.
// Zero fields default to 64 KiB and 32 levels. Depth cannot exceed 1024.
type TransferLimits struct {
	Bytes, Depth int
}

const (
	valueBytes = 32
	maxDepth   = 1024
)

type budget struct {
	left int
	kind error
}

// Reserve all known entries before allocating. Never multiply an unchecked
// container length or allocate storage based on the largest Lua key.
func (b *budget) entries(n int) error {
	if n > b.left/valueBytes {
		return fmt.Errorf("%w: copy budget exceeded", b.kind)
	}
	b.left -= n * valueBytes
	return nil
}

func (b *budget) clone(s string) (string, error) {
	if len(s) > b.left {
		return "", fmt.Errorf("%w: copy budget exceeded", b.kind)
	}
	b.left -= len(s)
	return strings.Clone(s), nil
}

func (e *Executor) prepare(ctx context.Context, c Call) (Call, error) {
	if err := e.check(ctx); err != nil {
		return Call{}, err
	}
	if len(c.Source) > e.cfg.MaxSource || len(c.Name) > maxMetadata || len(c.ID) > maxMetadata {
		return Call{}, fmt.Errorf("%w: source, name or ID too long", ErrInput)
	}
	b := budget{left: e.cfg.Input.Bytes, kind: ErrInput}
	if err := b.entries(1); err != nil {
		return Call{}, err
	}
	input, err := b.freeze(ctx, c.Input, e.cfg.Input.Depth, make(map[identity]bool))
	if err != nil {
		return Call{}, err
	}
	c.Input = input
	c.Source = bytes.Clone(c.Source)
	c.Name, c.ID = strings.Clone(c.Name), strings.Clone(c.ID)
	if err := ctx.Err(); err != nil {
		return Call{}, err
	}
	return c, nil
}

// Only the current path matters. Two slices may start at the same element
// but expose different subtrees, so their lengths are part of the identity.
type identity struct {
	ptr uintptr
	len int // -1 for maps
}

func (b *budget) freeze(ctx context.Context, v Value, depth int, path map[identity]bool) (Value, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var id identity
	var n int
	switch x := v.(type) {
	case nil:
		if len(path) != 0 {
			return nil, fmt.Errorf("%w: nested nil", ErrInput)
		}
		return nil, nil
	case bool, int64:
		return x, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, fmt.Errorf("%w: non-finite number", ErrInput)
		}
		return x, nil
	case string:
		return b.clone(x)
	case []any:
		n = len(x)
		id = identity{reflect.ValueOf(x).Pointer(), n}
	case map[string]any:
		n = len(x)
		id = identity{reflect.ValueOf(x).Pointer(), -1}
	default:
		return nil, fmt.Errorf("%w: unsupported value", ErrInput)
	}
	if depth == 0 || path[id] {
		return nil, fmt.Errorf("%w: cyclic or deeply nested value", ErrInput)
	}
	if err := b.entries(n); err != nil {
		return nil, err
	}
	path[id] = true
	defer delete(path, id)
	if list, ok := v.([]any); ok {
		out := make([]any, n)
		for i, item := range list {
			value, err := b.freeze(ctx, item, depth-1, path)
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	}
	out := make(map[string]any, n)
	for key, item := range v.(map[string]any) {
		name, err := b.clone(key)
		if err != nil {
			return nil, err
		}
		value, err := b.freeze(ctx, item, depth-1, path)
		if err != nil {
			return nil, err
		}
		out[name] = value
	}
	return out, nil
}

// pushInput only sees the validated, privately owned tree from prepare.
func pushInput(ctx context.Context, r *rt.Runtime, v Value) (rt.Value, error) {
	if err := ctx.Err(); err != nil {
		return rt.NilValue, err
	}
	switch x := v.(type) {
	case nil:
		return rt.NilValue, nil
	case bool:
		return rt.BoolValue(x), nil
	case int64:
		return rt.IntValue(x), nil
	case float64:
		return rt.FloatValue(x), nil
	case string:
		r.RequireBytes(len(x))
		return rt.StringValue(x), nil
	case []any:
		t := r.NewTable()
		for i, item := range x {
			value, err := pushInput(ctx, r, item)
			if err != nil {
				return rt.NilValue, err
			}
			r.SetTable(t, rt.IntValue(int64(i+1)), value)
		}
		return rt.TableValue(t), nil
	case map[string]any:
		t := r.NewTable()
		for key, item := range x {
			value, err := pushInput(ctx, r, item)
			if err != nil {
				return rt.NilValue, err
			}
			r.RequireBytes(len(key))
			r.SetEnv(t, key, value)
		}
		return rt.TableValue(t), nil
	default:
		return rt.NilValue, ErrInput
	}
}

func (b *budget) copyOutput(ctx context.Context, r *rt.Runtime, v rt.Value, depth int, path map[*rt.Table]bool) (Value, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.entries(1); err != nil {
		return nil, err
	}
	switch v.Type() {
	case rt.NilType:
		return nil, nil
	case rt.BoolType:
		return v.AsBool(), nil
	case rt.IntType:
		return v.AsInt(), nil
	case rt.FloatType:
		f := v.AsFloat()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%w: non-finite number", ErrOutput)
		}
		return f, nil
	case rt.StringType:
		return b.clone(v.AsString())
	case rt.TableType:
		// Inspect only raw entries, never __pairs, __index or __len.
	default:
		return nil, fmt.Errorf("%w: unsupported %s", ErrOutput, v.TypeName())
	}
	t := v.AsTable()
	if t.Metatable() != nil || depth == 0 || path[t] {
		return nil, fmt.Errorf("%w: metatable, cycle or excessive depth", ErrOutput)
	}
	path[t] = true
	defer delete(path, t)
	var list map[int64]any
	var record map[string]any
	for k := rt.NilValue; ; {
		key, item, ok := t.Next(k)
		if !ok {
			return nil, fmt.Errorf("%w: invalid table traversal", ErrOutput)
		}
		if key.IsNil() {
			break
		}
		k = key
		r.RequireCPU(1)
		i, integer := key.TryInt()
		name, str := key.TryString()
		switch {
		case str && list == nil:
			var err error
			name, err = b.clone(name)
			if err != nil {
				return nil, err
			}
		case integer && i > 0 && record == nil:
		default:
			return nil, fmt.Errorf("%w: invalid or mixed table keys", ErrOutput)
		}
		value, err := b.copyOutput(ctx, r, item, depth-1, path)
		if err != nil {
			return nil, err
		}
		if str {
			if record == nil {
				record = make(map[string]any)
			}
			record[name] = value
		} else {
			if list == nil {
				list = make(map[int64]any)
			}
			list[i] = value
		}
	}
	if list == nil {
		if record == nil {
			record = make(map[string]any)
		}
		return record, nil
	}
	out := make([]any, len(list))
	for i, item := range list {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if i > int64(len(list)) {
			return nil, fmt.Errorf("%w: sparse list", ErrOutput)
		}
		out[i-1] = item
	}
	return out, nil
}
