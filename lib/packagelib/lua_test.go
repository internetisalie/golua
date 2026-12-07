package packagelib_test

import (
	"testing"

	"github.com/internetisalie/golua/lib"
	"github.com/internetisalie/golua/luatesting"
)

func TestPackageLib(t *testing.T) {
	luatesting.RunLuaTestsInDir(t, "lua", lib.LoadAll)
}
