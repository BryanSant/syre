package host

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
)

// WindowState is the window's size and place, kept in <Dirs.State>/window.json. X and
// Y are only known on X11 (GTK 3); Wayland never tells a window where it is.
type WindowState struct {
	Width     int  `json:"width"`
	Height    int  `json:"height"`
	X         int  `json:"x,omitempty"`
	Y         int  `json:"y,omitempty"`
	Placed    bool `json:"placed,omitempty"` // X and Y are set
	Maximized bool `json:"maximized,omitempty"`
}

// Window size limits: the default, and the range a saved size must fall in.
const (
	DefaultWidth  = 1280
	DefaultHeight = 860
	minSize       = 360
	maxSize       = 16384
)

// StateFile is window.json in dir (Dirs.State).
func StateFile(dir string) string { return filepath.Join(dir, "window.json") }

// LoadState reads the saved state, or the default (maximized) when there is none or it
// makes no sense.
func LoadState(path string) WindowState {
	def := WindowState{Width: DefaultWidth, Height: DefaultHeight, Maximized: true}
	b, err := os.ReadFile(path)
	if err != nil {
		return def
	}
	var s WindowState
	if json.Unmarshal(b, &s) != nil || !sane(s.Width) || !sane(s.Height) {
		return def
	}
	if s.X < -maxSize || s.X > maxSize || s.Y < -maxSize || s.Y > maxSize {
		s.X, s.Y, s.Placed = 0, 0, false
	}
	return s
}

func sane(n int) bool { return n >= minSize && n <= maxSize }

// SaveState writes s to path (a temp file, then a rename).
func SaveState(path string, s WindowState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
