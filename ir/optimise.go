package ir

// A Pass rewrites a function's code, keeping its meaning.  Passes run on the
// IR between the AST compiler and the code generator; notes/ir-passes.md says
// what a pass may assume.  They need not keep TakeRegister and
// ReleaseRegister right: the code generator computes register lifetimes
// itself.
type Pass func(Code) Code

// Optimise applies the passes, in order, to every function in consts.  It
// first works out which registers are fixed (markFixed), which for cells
// needs the whole chunk, so that the passes can rely on it.
func Optimise(consts []Constant, passes ...Pass) []Constant {
	return ApplyPasses(markFixed(consts), passes...)
}

// StripLocals is a pass that drops the local variable metadata (Locals and
// ParamNames) of a function, for code compiled without debug info: nothing
// then pays for it, at compile time, in binary chunks or in memory quotas.
// It should come first, so that the other passes need not maintain it.
func StripLocals(c Code) Code {
	c.Locals = nil
	c.ParamNames = nil
	return c
}

// ApplyPasses applies the passes, in order, to every function in consts without
// running markFixed. Used for debug-info compilation where upvalues and locals
// must remain live and mutable via debug.setlocal/setupvalue and debugger EXEC.
func ApplyPasses(consts []Constant, passes ...Pass) []Constant {
	out := make([]Constant, len(consts))
	for i, k := range consts {
		if c, ok := k.(*Code); ok {
			oc := *c
			for _, pass := range passes {
				oc = pass(oc)
			}
			out[i] = &oc
		} else {
			out[i] = k
		}
	}
	return out
}
