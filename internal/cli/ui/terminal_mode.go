package ui

// enableTerminalMode returns a restoration function only when it changed the mode.
func enableTerminalMode(
	get func() (uint32, error),
	set func(uint32) error,
	unsupported func(error) bool,
	vtBit uint32,
) (bool, func() error, error) {
	mode, err := get()
	if err != nil {
		return false, nil, err
	}
	if mode&vtBit != 0 {
		return true, nil, nil
	}
	if err := set(mode | vtBit); err != nil {
		if unsupported(err) {
			return false, nil, nil
		}
		return false, nil, err
	}
	return true, func() error { return set(mode) }, nil
}
