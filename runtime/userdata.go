package runtime

import (
	"unsafe"
	"weak"

	"github.com/internetisalie/golua/runtime/internal/luagc"
)

type ResourceReleaser interface {
	ReleaseResources()
}

func releaseResources(refs []luagc.Value) {
	var failure any
	for _, r := range refs {
		if rr, ok := r.(ResourceReleaser); ok {
			if p := releaseResource(rr); p != nil && failure == nil {
				failure = p
			}
		}
	}
	if failure != nil {
		panic(failure)
	}
}

// A host panic must reach its caller, but first release the rest of the batch.
func releaseResource(rr ResourceReleaser) (failure any) {
	defer func() { failure = recover() }()
	rr.ReleaseResources()
	return nil
}

type UserDataResourceReleaser interface {
	ReleaseResources(d *UserData)
}

// A UserData is a Go value of any type wrapped to be used as a Lua value.  It
// has a metatable which may allow Lua code to interact with it.
type UserData struct {
	value interface{}
	meta  *Table

	// The first pool to register Go cleanup owns it for the lifetime of
	// this userdata, including its finalizer clones. A shared context uses
	// the same pool; an isolated context cannot take over the resource.
	// Don't keep the entire pool alive if the userdata escapes its scope.
	releaseOwner weak.Pointer[WeakPool]
}

var _ ResourceReleaser = (*UserData)(nil)

// NewUserData returns a new UserData pointer for the value v, giving it meta as
// a metatable.  This does not register a GC finalizer because access to a
// runtime is needed for that.
func NewUserData(v interface{}, meta *Table) *UserData {
	return &UserData{value: v, meta: meta}
}

// Value returns the userdata's value.
func (d *UserData) Value() interface{} {
	return d.value
}

// Metatable returns the userdata's metatable.
func (d *UserData) Metatable() *Table {
	return d.meta
}

// SetMetatable sets d's metatable to m.
func (d *UserData) SetMetatable(m *Table) {
	d.meta = m
}

var _ luagc.Value = (*UserData)(nil)

func (d *UserData) Key() luagc.Key {
	return d.value
}

func (d *UserData) Clone() luagc.Value {
	clone := new(UserData)
	*clone = *d
	return clone
}

// MarkFlags reports the Lua finalization and Go cleanup the userdata supports.
func (d *UserData) MarkFlags() (flags luagc.MarkFlags) {
	_, ok := d.value.(UserDataResourceReleaser)
	if ok {
		flags |= luagc.Release
	}
	if !RawGet(d.meta, MetaFieldGcValue).IsNil() {
		flags |= luagc.Finalize
	}
	return flags
}

func (r *Runtime) markUserData(d *UserData) {
	flags := d.MarkFlags()
	if flags&luagc.Release != 0 {
		if d.releaseOwner == (weak.Pointer[WeakPool]{}) {
			d.releaseOwner = weak.Make(r.weakRefPool)
		} else if d.releaseOwner.Value() != r.weakRefPool {
			// Keep __gc in the context that set it. Moving the child's
			// finalizer to the owner would let it outlive cancellation.
			flags &^= luagc.Release
			if flags == 0 {
				// Mark ignores zero flags. A previous assignment in this
				// context may have installed a __gc that was just removed.
				r.weakRefPool.clearUserDataFinalizer(d)
				return
			}
		}
	}
	r.addFinalizer(d, flags)
}

func (p *WeakPool) clearUserDataFinalizer(d *UserData) {
	p.mx.Lock()
	defer p.mx.Unlock()
	if entry := p.entries[d.Key()]; entry != nil {
		entry.setFlag(weFinalized)
	}
}

// ReleaseResources asks the wrapped value to release its Go resources.
func (d *UserData) ReleaseResources() {
	if pf, ok := d.value.(UserDataResourceReleaser); ok {
		pf.ReleaseResources(d)
	}
}

// NewUserDataValue creates a Value containing the user data with the given Go
// value and metatable. It registers Go resource cleanup and any __gc
// metamethod in the current context's pool.
func (r *Runtime) NewUserDataValue(iface interface{}, meta *Table) Value {
	r.RequireSize(unsafe.Sizeof(UserData{}))
	udata := NewUserData(iface, meta)
	r.markUserData(udata)
	return UserDataValue(udata)
}

//
// LightUserData
//

// A LightUserData is some Go value of unspecified type wrapped to be used as a
// lua Value.
type LightUserData struct {
	Data interface{}
}
