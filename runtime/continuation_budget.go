//go:build !noquotas

package runtime

// A coroutine can finish a frame under a different budget than the one
// that allocated it. Give each hard memory budget a distinct identity.
// Suspended frames retain only this byte, never the context or its parents.
type continuationBudget struct {
	owner *byte
}

func (m *runtimeContextManager) resetBudget() {
	m.budget = continuationBudget{}
	if m.hardLimits.Memory != 0 {
		m.budget.owner = new(byte)
	}
}

func (r *Runtime) continuationBudget() continuationBudget {
	if r.trackMem {
		return r.budget
	}
	return continuationBudget{}
}

// A variadic Go call can receive arguments in several contexts, e.g. if
// another argument yields. Don't refund a mixed allocation as one charge.
func (b *continuationBudget) extend(r *Runtime) {
	if *b != r.continuationBudget() {
		*b = continuationBudget{}
	}
}

func (b continuationBudget) release(r *Runtime, bytes uintptr) {
	if b.owner != nil {
		b.releaseTracked(r, bytes)
	}
}

func (b continuationBudget) releaseTracked(r *Runtime, bytes uintptr) {
	// A popped budget may already have been charged to its parent. Keep
	// that charge conservative rather than crediting a different budget.
	for m := &r.runtimeContextManager; m != nil; m = m.parent {
		if m.budget == b {
			m.ReleaseSize(bytes)
			return
		}
	}
}
