module github.com/internetisalie/golua

go 1.25

require github.com/arnodel/strftime v0.1.6

// Dependencies of cmd/golua-repl and its editor package (cmd/golua-repl/edit,
// from github.com/arnodel/edit), not used by core packages.
require (
	github.com/atotto/clipboard v0.1.4
	github.com/gdamore/encoding v1.0.0 // indirect
	github.com/gdamore/tcell/v2 v2.4.0
	github.com/lucasb-eyer/go-colorful v1.0.3 // indirect
	github.com/mattn/go-runewidth v0.0.10 // indirect
	github.com/rivo/uniseg v0.1.0 // indirect
	golang.org/x/sys v0.0.0-20220114195835-da31bd327af9 // indirect
	golang.org/x/term v0.0.0-20201210144234-2321bbc49cbf // indirect
	golang.org/x/text v0.3.6 // indirect
)
