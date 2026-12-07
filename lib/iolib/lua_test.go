package iolib_test

import (
	"testing"

	"github.com/internetisalie/golua/lib"
	"github.com/internetisalie/golua/luatesting"
)

func TestIoLib(t *testing.T) {
	luatesting.RunLuaTestsInDir(t, "lua", lib.LoadAll)
}
