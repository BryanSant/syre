package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/guest"
	"github.com/BryanSant/syre/internal/install"
	"github.com/BryanSant/syre/internal/syrehome"
	"github.com/google/uuid"
)

// The local socket (SYR-K1B60). A syred without a controller URL serves the hub on
// an AF_UNIX socket (every OS, Windows 10 1803+ included) in this user's runtime
// directory (syrehome.RuntimeDir: /tmp/syre-<uid>, or %LOCALAPPDATA%\Syre\run), a
// directory only the user can open (0700 and checked, or a protected user-only DACL on
// Windows): <runtime dir>/<key>.sock, the key a hash of the state directory and the
// worker id (syrehome.SocketKey). The hub reaches it directly when it runs on the same
// machine, and over SSH otherwise: the hub key's forced command is `syred attach`,
// which bridges the SSH session's stdin/stdout to the socket. Keying the path by home
// and identity lets daemons sharing a home directory (a container and its host) each
// have their own, and keeps the path short whatever the home's path is.

// LocalSocketPath is where the daemon with workerID listens ("" if there is no state
// directory or runtime directory, or the id is not a UUID).
func LocalSocketPath(stateDir, workerID string) string {
	if stateDir == "" {
		stateDir = defaultStateDir()
	}
	if stateDir == "" {
		return ""
	}
	if u, err := uuid.Parse(workerID); err != nil || u.String() != workerID {
		return ""
	}
	dir := syrehome.RuntimeDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, syrehome.SocketKey(stateDir, workerID)+".sock")
}

// DialLocal connects to the local socket at path once its directory checks out
// (syrehome.CheckRuntimeDir: on a shared /tmp, a directory another user made could hold
// a socket that is not syred's).
func DialLocal(ctx context.Context, path string) (net.Conn, error) {
	if err := syrehome.CheckRuntimeDir(filepath.Dir(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}

// listenLocal listens on path, replacing a stale socket file left by a daemon that did
// not exit cleanly but refusing to take over one another live daemon still serves.
func listenLocal(path string) (net.Listener, error) {
	if path == "" {
		return nil, errors.New("no local socket path (no state directory, runtime directory or worker id)")
	}
	if max := syrehome.MaxSocketPath(runtime.GOOS); len(path) > max {
		return nil, fmt.Errorf("socket path %s is %d bytes, over the %d this OS allows", path, len(path), max)
	}
	dir := filepath.Dir(path)
	if err := syrehome.EnsureRuntimeDir(dir); err != nil {
		return nil, err
	}
	if err := install.RestrictDir(dir); err != nil {
		return nil, fmt.Errorf("restrict %s: %w", dir, err)
	}
	if _, err := os.Lstat(path); err == nil {
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			_ = c.Close()
			return nil, fmt.Errorf("another syred is already listening on %s (stop that one first: `syred stop`)", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale socket %s: %w", path, err)
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(true)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(path, 0o600)
	}
	return ln, nil
}

// AttachRequest picks the identity `syred attach` connects to: the worker id the
// hub asked for (the last word of SSH_ORIGINAL_COMMAND, or an argument), which must be
// in allow when the forced command restricts it; with no request, the only allowed id.
func AttachRequest(requested string, allow []string) (string, error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if f := strings.Fields(requested); len(f) > 0 {
		requested = f[len(f)-1]
	}
	if requested != "" {
		if u, err := uuid.Parse(requested); err != nil || u.String() != requested {
			requested = ""
		}
	}
	switch {
	case requested != "" && (len(allow) == 0 || containsFold(allow, requested)):
		return requested, nil
	case requested != "":
		return "", fmt.Errorf("worker %s is not allowed for this key", requested)
	case len(allow) == 1:
		return strings.ToLower(allow[0]), nil
	default:
		return "", errors.New("no worker id requested")
	}
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(strings.TrimSpace(v), s) {
			return true
		}
	}
	return false
}

// Attach bridges in/out (the SSH session) to the daemon's socket at path until either
// side closes.
func Attach(ctx context.Context, path string, in io.Reader, out io.Writer) error {
	conn, err := DialLocal(ctx, path)
	if err != nil {
		return fmt.Errorf("syred is not running here (no socket at %s): %w", path, err)
	}
	defer conn.Close()
	done := make(chan error, 2)
	go func() {
		_, err := io.Copy(conn, in)
		// The hub hung up: tell the daemon no more is coming, and let its reply drain.
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
		done <- err
	}()
	go func() {
		_, err := io.Copy(out, conn)
		done <- err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		// Either direction ending ends the session: a hub that went away never comes
		// back on this stream, and a daemon that closed has nothing more to say.
		return err
	}
}

// AttachOrGuest attaches to a local daemon socket for workerID, or—when no local socket
// exists—looks up workerID in <stateDir>/guests.json and proxies stdio through the
// matching guest driver's ExecAttach (docs/design/guest-machines.md).
func AttachOrGuest(ctx context.Context, stateDir, workerID string, in io.Reader, out, errOut io.Writer) error {
	path := LocalSocketPath(stateDir, workerID)
	if path == "" {
		return errors.New("no state directory for the local socket")
	}
	if _, err := os.Lstat(path); err == nil {
		return Attach(ctx, path, in, out)
	}
	reg, err := guest.LoadRegistry(stateDir)
	if err == nil {
		if entry, ok := reg.Get(workerID); ok {
			drv := guest.DriverFor(entry.Kind)
			if drv == nil {
				return fmt.Errorf("guest %s uses unsupported driver %q", workerID, entry.Kind)
			}
			return guest.ExecAttach(ctx, drv, entry, in, out, errOut)
		}
	}
	return Attach(ctx, path, in, out)
}
