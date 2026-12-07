package runtime

import (
	"github.com/internetisalie/golua/astcomp"
	"github.com/internetisalie/golua/ir"
)

// CompileWithLocalsAndCopyPropagation compiles src keeping local variable
// metadata and running copy propagation, as debug info does when a function
// runs out of registers.  For tests in package runtime_test.
func CompileWithLocalsAndCopyPropagation(r *Runtime, name, src string) (*Closure, error) {
	stat, _, err := r.ParseLuaChunk(name, []byte(src))
	if err != nil {
		return nil, err
	}
	kidx, constants, err := astcomp.CompileLuaChunk(name, *stat)
	if err != nil {
		return nil, err
	}
	unit, err := compileIR(name, kidx, ir.Optimise(constants, ir.PropagateCopies, ir.LowerCells), false)
	if err != nil {
		return nil, err
	}
	return r.LoadLuaUnit(unit, TableValue(r.GlobalEnv())), nil
}
