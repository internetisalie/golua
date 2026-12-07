package runtime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"unsafe"

	"github.com/internetisalie/golua/code"
)

var marshalPrefix = []byte{6, 0, 4}
var ErrInvalidMarshalPrefix = errors.New("Invalid marshal prefix")

// marshalFormat is the version of the format of marshalled values, written
// after marshalPrefix.  Only values of this version can be unmarshalled.
//
// It is unrelated to golua's release numbers and goes up at most once between
// two releases.  The first change after a release to what a binary chunk holds
// or how it runs bumps it: the opcodes, their encoding or meaning, what the
// run loop relies on the compiler for, or the layout below.  Later changes
// before the next release keep it.  TestMarshalFormat fails when the files
// that define the format change, as a reminder.
//
// Versions start at 16, above every value type tag: a value marshalled before
// there were versions has a type tag where the version is now.
const (
	marshalFormat    byte = 17
	minMarshalFormat byte = 16
)

// HasMarshalPrefix returns true if the byte slice passed starts witht the magic
// prefix for Lua marshalled values.
func HasMarshalPrefix(bs []byte) bool {
	return len(bs) >= len(marshalPrefix) && bytes.Equal(marshalPrefix, bs[:len(marshalPrefix)])
}

// MarshalConst serializes a const value to the writer w.
func MarshalConst(w io.Writer, c Value, budget uint64) (used uint64, err error) {
	defer func() {
		if r := recover(); r == budgetConsumed {
			used = budget
		}
	}()
	if _, err := w.Write(slices.Concat(marshalPrefix, []byte{marshalFormat})); err != nil {
		return 0, err
	}
	bw := bwriter{w: w, budget: budget}
	bw.writeConst(c)
	return budget - bw.budget, bw.err
}

// UnmarshalConst reads from r to deserialize a const value.
func UnmarshalConst(r io.Reader, budget uint64) (v Value, used uint64, err error) {
	defer func() {
		if r := recover(); r == budgetConsumed {
			used = budget
		}
	}()
	hdr := make([]byte, len(marshalPrefix)+1)
	_, err = io.ReadFull(r, hdr)
	format := hdr[len(marshalPrefix)]
	switch {
	case !bytes.Equal(hdr[:len(marshalPrefix)], marshalPrefix):
		err = ErrInvalidMarshalPrefix
	case err == nil && (format < minMarshalFormat || format > marshalFormat):
		err = fmt.Errorf("binary chunk format %d, this golua reads format %d..%d", format, minMarshalFormat, marshalFormat)
	}
	if err != nil {
		return
	}
	br := breader{r: r, budget: budget, format: format}
	v = br.readConst()
	if format < 17 {
		// Format 16 does not say which function is the main chunk: the
		// one the binary chunk holds is taken to be.
		if c, ok := v.TryCode(); ok && c != nil {
			c.IsMain = true
		}
	}
	return v, budget - br.budget, br.err
}

// Flags of a marshalled local variable (code.LocalVar).
const (
	localFlagBox      uint8 = 1 << iota // IsBox
	localFlagReadOnly                   // ReadOnly
)

// bwriter: helper data struture to serialise values
type bwriter struct {
	w   io.Writer
	err error

	budget uint64
}

func (w *bwriter) writeConst(c Value) {
	switch c.Type() {
	case IntType:
		w.consumeBudget(1 + 8)
		w.write(IntType, c.AsInt())
	case FloatType:
		w.consumeBudget(1 + 8)
		w.write(FloatType, c.AsFloat())
	case StringType:
		w.consumeBudget(1 + 0) // w.writeString will consume the string budget
		w.write(StringType, c.AsString())
	case CodeType:
		w.writeCode(c.AsCode())
	// Booleans and nil are inlined so this shouldn't be neeeded.  Keeping
	// around in case this is reversed
	//
	//  case BoolType:
	//  w.consumeBudget(1 + 1)
	//  w.write(BoolType, c.AsBool())
	// case NilType:
	//  w.consumeBudget(1)
	//  w.write(NilType)
	default:
		w.err = errInvalidValueType
	}
}

func (w *bwriter) writeCode(c *Code) {
	w.consumeBudget(1 + 0 + 0 + 8 + 8 + 8)
	w.write(
		CodeType,
		c.source,
		c.name,
		int64(len(c.code)), c.code,
		int64(len(c.lines)), c.lines,
		int64(len(c.consts)),
	)
	for _, k := range c.consts {
		w.writeConst(k)
	}
	w.consumeBudget(2 + 2 + 8)
	w.write(
		c.UpvalueCount,
		c.RegCount,
		int64(len(c.UpNames)),
	)
	for _, n := range c.UpNames {
		w.writeString(n)
	}
	w.consumeBudget(8 + 3*uint64(len(c.entryLoads)))
	w.write(int64(len(c.entryLoads)))
	for _, l := range c.entryLoads {
		w.write(l.Up, l.Reg, l.Box)
	}
	w.consumeBudget(4 + 4 + 1 + 1 + 1)
	w.write(c.LineDefined, c.LastLineDefined, c.IsMain, c.ParamCount, c.IsVararg)
	locals, paramNames := c.Locals(), c.ParamNames()
	w.consumeBudget(8 + 10*uint64(len(locals)))
	w.write(int64(len(locals)))
	for _, lv := range locals {
		w.writeString(lv.Name)
		// The last byte was a bool IsBox, and is now flags, of which IsBox
		// is bit 0, so that what was written before reads the same.
		var flags uint8
		if lv.IsBox {
			flags |= localFlagBox
		}
		if lv.ReadOnly {
			flags |= localFlagReadOnly
		}
		w.write(lv.Reg, lv.StartPC, lv.EndPC, flags)
	}
	w.consumeBudget(8)
	w.write(int64(len(paramNames)))
	for _, n := range paramNames {
		w.writeString(n)
	}
}

func (w *bwriter) write(xs ...interface{}) {
	if w.err != nil {
		return
	}
	for _, x := range xs {
		switch xx := x.(type) {
		case string:
			w.writeString(xx)
		default:
			w.err = binary.Write(w.w, binary.LittleEndian, x)
		}
		if w.err != nil {
			return
		}
	}
}

func (w *bwriter) writeString(s string) {
	w.consumeBudget(uint64(8 + len(s)))
	w.write(int64(len(s)))
	if w.err == nil {
		_, w.err = w.w.Write([]byte(s))
	}
}

func (w *bwriter) consumeBudget(amount uint64) {
	if w.budget == 0 {
		return
	}
	if w.budget < amount {
		panic(budgetConsumed)
	}
	w.budget -= amount
}

var budgetConsumed interface{} = "budget consumed"

//
// breader: helper datastructure to deserialize values
//

type breader struct {
	r   io.Reader
	err error

	budget uint64
	format byte
}

func (r *breader) readConst() (v Value) {
	var tp ValueType
	r.read(1, &tp)
	if r.err != nil {
		return
	}
	switch tp {
	case IntType:
		var x int64
		r.read(8, &x)
		v = IntValue(x)
	case FloatType:
		var x float64
		r.read(8, &x)
		v = FloatValue(x)
	case StringType:
		s := r.readString()
		v = StringValue(s)
	case CodeType:
		x := new(Code)
		r.readCode(x)
		if r.err == nil {
			r.consumeBudget(uint64(unsafe.Sizeof(lookupHint{})) * uint64(len(x.code)))
			x.slotCache = make([]lookupHint, len(x.code))
			x.regClass, x.regSize = poolClass32(int(x.RegCount))
			r.err = x.verify()
		}
		v = CodeValue(x)
	// Booleans and nil are inlined so this shouldn't be needed.  Keeping around
	// in case this is reversed.
	//
	// case BoolType:
	// 	var x bool
	// 	r.read(1, &x)
	// 	v = BoolValue(x)
	// case NilType:
	// 	v = NilValue
	default:
		r.err = errInvalidValueType
	}
	if r.err != nil {
		return NilValue
	}
	return v
}

const maxChunkedInitCap = 1024

func (r *breader) readSliceLen(elemSize uint64) (int, bool) {
	var sz int64
	r.read(8, &sz)
	if r.err != nil {
		return 0, false
	}
	if sz < 0 || sz > int64(^uint(0)>>1) || (elemSize > 0 && uint64(sz) > (^uint64(0))/elemSize) {
		r.err = errors.New("invalid slice length")
		return 0, false
	}
	if sz > 0 && elemSize > 0 {
		r.consumeBudget(elemSize * uint64(sz))
	}
	return int(sz), true
}

func readChunkedSlice[T any](r *breader, n int) []T {
	if n == 0 || r.err != nil {
		return nil
	}
	out := make([]T, 0, min(n, maxChunkedInitCap))
	var tmp [maxChunkedInitCap]T
	for rem := n; rem > 0; {
		k := min(rem, maxChunkedInitCap)
		if err := binary.Read(r.r, binary.LittleEndian, tmp[:k]); err != nil {
			r.err = err
			return nil
		}
		out = append(out, tmp[:k]...)
		rem -= k
	}
	return out
}

func (r *breader) readCode(c *Code) {
	r.read(0, &c.source, &c.name)
	n, ok := r.readSliceLen(4)
	if !ok {
		return
	}
	c.code = readChunkedSlice[code.Opcode](r, n)
	if r.err != nil {
		return
	}
	n, ok = r.readSliceLen(4)
	if !ok {
		return
	}
	c.lines = readChunkedSlice[int32](r, n)
	if r.err != nil {
		return
	}
	n, ok = r.readSliceLen(0)
	if !ok {
		return
	}
	if n > 0 {
		c.consts = make([]Value, 0, min(n, maxChunkedInitCap))
		for i := 0; i < n && r.err == nil; i++ {
			c.consts = append(c.consts, r.readConst())
		}
	}
	if r.err != nil {
		return
	}
	r.read(2+2, &c.UpvalueCount, &c.RegCount)
	n, ok = r.readSliceLen(0)
	if !ok {
		return
	}
	if n > 0 {
		c.UpNames = make([]string, 0, min(n, maxChunkedInitCap))
		for i := 0; i < n && r.err == nil; i++ {
			c.UpNames = append(c.UpNames, r.readString())
		}
	}
	if r.err != nil {
		return
	}
	n, ok = r.readSliceLen(3)
	if !ok {
		return
	}
	if n > 0 {
		c.entryLoads = make([]code.EntryLoad, 0, min(n, maxChunkedInitCap))
		for i := 0; i < n && r.err == nil; i++ {
			var l code.EntryLoad
			r.read(0, &l.Up, &l.Reg, &l.Box)
			c.entryLoads = append(c.entryLoads, l)
		}
	}
	if r.err != nil {
		return
	}
	if r.format >= 17 {
		r.read(4+4+1+1+1, &c.LineDefined, &c.LastLineDefined, &c.IsMain, &c.ParamCount, &c.IsVararg)
		n, ok = r.readSliceLen(10)
		if !ok {
			return
		}
		var dbg codeDebug
		if n > 0 {
			dbg.locals = make([]code.LocalVar, 0, min(n, maxChunkedInitCap))
			for i := 0; i < n && r.err == nil; i++ {
				var lv code.LocalVar
				lv.Name = r.readString()
				var flags uint8
				r.read(0, &lv.Reg, &lv.StartPC, &lv.EndPC, &flags)
				lv.IsBox = flags&localFlagBox != 0
				lv.ReadOnly = flags&localFlagReadOnly != 0
				dbg.locals = append(dbg.locals, lv)
			}
		}
		if r.err != nil {
			return
		}
		n, ok = r.readSliceLen(0)
		if !ok {
			return
		}
		if n > 0 {
			dbg.paramNames = make([]string, 0, min(n, maxChunkedInitCap))
			for i := 0; i < n && r.err == nil; i++ {
				dbg.paramNames = append(dbg.paramNames, r.readString())
			}
		}
		if dbg.locals != nil || dbg.paramNames != nil {
			r.consumeBudget(uint64(unsafe.Sizeof(dbg)))
			c.debug = &dbg
		}
	}
}

func (r *breader) read(sz uint64, xs ...interface{}) {
	if r.err != nil {
		return
	}
	r.consumeBudget(sz)
	for _, x := range xs {
		switch xx := x.(type) {
		case *string:
			*xx = r.readString()
		default:
			r.err = binary.Read(r.r, binary.LittleEndian, x)
		}
		if r.err != nil {
			return
		}
	}
}

func (r *breader) readString() (s string) {
	if r.err != nil {
		return
	}
	var sl int64
	r.read(8, &sl)
	if r.err != nil {
		return
	}
	if sl < 0 || sl > int64(^uint(0)>>1) {
		r.err = errors.New("invalid string length")
		return
	}
	r.consumeBudget(uint64(sl))
	if sl == 0 {
		return ""
	}
	const chunk = 4096
	n := int(sl)
	if n <= chunk {
		b := make([]byte, n)
		_, r.err = io.ReadFull(r.r, b)
		if r.err == nil {
			s = string(b)
		}
		return
	}
	buf := make([]byte, 0, chunk)
	var tmp [chunk]byte
	for rem := n; rem > 0; {
		k := min(rem, chunk)
		if _, err := io.ReadFull(r.r, tmp[:k]); err != nil {
			r.err = err
			return ""
		}
		buf = append(buf, tmp[:k]...)
		rem -= k
	}
	return string(buf)
}

func (r *breader) consumeBudget(amount uint64) {
	if r.budget == 0 {
		return
	}
	if r.budget < amount {
		panic(budgetConsumed)
	}
	r.budget -= amount
}

var errInvalidValueType = errors.New("Invalid value type")
