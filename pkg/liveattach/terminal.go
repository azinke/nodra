package liveattach

import "context"

// Size is a terminal size in character cells.
type Size struct {
	Rows, Columns uint16
}

func (size Size) valid() bool { return size.Rows > 0 && size.Columns > 0 }

type terminalKey struct{}
type terminalState struct {
	initial Size
	resizes <-chan Size
}

// TerminalSize supplies the initial size and subsequent resize notifications
// to a backend shell handler. A non-terminal client uses 24 by 80.
func TerminalSize(ctx context.Context) (Size, <-chan Size) {
	state, _ := ctx.Value(terminalKey{}).(terminalState)
	if !state.initial.valid() {
		state.initial = Size{Rows: 24, Columns: 80}
	}
	return state.initial, state.resizes
}
