package lib

import (
	"github.com/internetisalie/golua/lib/base"
	"github.com/internetisalie/golua/lib/coroutine"
	"github.com/internetisalie/golua/lib/debuglib"
	"github.com/internetisalie/golua/lib/golib"
	"github.com/internetisalie/golua/lib/iolib"
	"github.com/internetisalie/golua/lib/mathlib"
	"github.com/internetisalie/golua/lib/oslib"
	"github.com/internetisalie/golua/lib/packagelib"
	"github.com/internetisalie/golua/lib/runtimelib"
	"github.com/internetisalie/golua/lib/stringlib"
	"github.com/internetisalie/golua/lib/tablelib"
	"github.com/internetisalie/golua/lib/utf8lib"
	rt "github.com/internetisalie/golua/runtime"
)

func LoadLibs(r *rt.Runtime, loaders ...packagelib.Loader) func() {
	var cleanups []func()
	for _, loader := range loaders {
		cleanup := loader.Run(r)
		if cleanup != nil {
			cleanups = append(cleanups, cleanup)
		}
	}
	return func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
}

func LoadAll(r *rt.Runtime) func() {
	return LoadLibs(
		r,
		base.LibLoader,
		packagelib.LibLoader,
		coroutine.LibLoader,
		stringlib.LibLoader,
		tablelib.LibLoader,
		mathlib.LibLoader,
		iolib.LibLoader,
		utf8lib.LibLoader,
		oslib.LibLoader,
		debuglib.LibLoader,
		golib.LibLoader,
		runtimelib.LibLoader,
	)
}
