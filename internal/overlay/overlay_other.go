//go:build !windows && !linux

package overlay

// New returns a no-op overlay on non-Windows platforms.
func New(_ Options) Overlay {
	return noopOverlay{}
}
