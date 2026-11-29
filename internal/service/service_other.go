//go:build !darwin

package service

// Install is not available on this platform.
func Install(program string) error {
	return ErrUnsupported
}

// Uninstall is not available on this platform.
func Uninstall() error {
	return ErrUnsupported
}

// Start is not available on this platform.
func Start() error {
	return ErrUnsupported
}

// Status reports that no service is installed, since none can be.
func Status() (State, error) {
	return State{}, nil
}
