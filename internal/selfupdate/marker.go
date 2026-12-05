package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/atomicfile"
)

// WatchTimeout is how long a new binary has to confirm before the rollback watch puts
// the old one back: 2 minutes, or SYRE_UPDATE_WATCH_SECONDS (the end-to-end test).
func WatchTimeout() time.Duration {
	if n, err := strconv.Atoi(os.Getenv("SYRE_UPDATE_WATCH_SECONDS")); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	return 2 * time.Minute
}

// Confirm records that the binary of version started properly: the rollback watch
// (Watch.Confirm) waits for it.
func Confirm(path, version string) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(version+"\n"), 0o600)
}

// Confirmed reports whether path confirms version.
func Confirmed(path, version string) bool {
	raw, err := os.ReadFile(path)
	return err == nil && strings.TrimSpace(string(raw)) == version
}

// RollBack is what a rollback watch records when it put the old binary back.
type RollBack struct {
	Version string    `json:"version"`
	At      time.Time `json:"at"`
	Reason  string    `json:"reason"`
}

func writeMarker(path string, v any) error {
	if path == "" {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

// TakeRollBack reads and removes a rollback record (ok false when there is none).
func TakeRollBack(path string) (RollBack, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return RollBack{}, false
	}
	_ = os.Remove(path)
	var r RollBack
	if json.Unmarshal(raw, &r) != nil {
		return RollBack{}, false
	}
	return r, true
}

// FileSHA256 is the hex SHA-256 of a file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SavePrevious copies the running binary to dst (the rollback copy a Watch restores).
func SavePrevious(exe, dst string) error {
	return atomicfile.ReplaceExecutable(exe, dst)
}
