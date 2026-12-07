package utf8lib_test

import (
	"testing"

	"github.com/internetisalie/golua/lib"
	"github.com/internetisalie/golua/luatesting"
)

func TestUtf8Lib(t *testing.T) {
	luatesting.RunLuaTestsInDir(t, "lua", lib.LoadAll)
}
