//go:build noquotas

package runtime

type continuationBudget struct{}

func (r *Runtime) continuationBudget() continuationBudget { return continuationBudget{} }
func (*continuationBudget) extend(*Runtime)               {}
func (continuationBudget) release(*Runtime, uintptr)      {}
