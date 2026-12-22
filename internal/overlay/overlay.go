package overlay

import "time"

// Options configures the visual screen-edge overlay.
type Options struct {
	Enabled         bool
	HideInCapture   bool          // if true, exclude overlay from screen_capture / screen recordings
	BorderColorHex  string        // e.g. "#1D6BF3"
	BorderThickness int           // base inset scale in pixels (4 to 32)
	IdleHideAfter   time.Duration // auto-hide duration after last activity
	OnCancel        func()        // optional callback invoked when the user presses physical Esc while active (Windows)
}

// Overlay displays a click-through visual indicator while an AI agent is actively controlling the host PC.
type Overlay interface {
	// Pulse shows (or keeps alive) the glowing border and updates the top status pill text.
	Pulse(label string)
	// Extend resets the idle timer only if the overlay is already visible (no-op when hidden).
	Extend(label string)
	// Hide immediately hides the overlay.
	Hide()
	// Close destroys the overlay resources and stops its background thread.
	Close() error
}

type noopOverlay struct{}

func (noopOverlay) Pulse(string)  {}
func (noopOverlay) Extend(string) {}
func (noopOverlay) Hide()         {}
func (noopOverlay) Close() error  { return nil }
