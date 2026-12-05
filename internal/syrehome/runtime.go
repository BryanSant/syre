package syrehome

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"runtime"
	"strings"
)

// The runtime directory holds the local sockets of this user's daemons (syred's
// <worker id> socket; see worker.LocalSocketPath). An AF_UNIX socket path has a hard
// limit (sun_path: 104 bytes with its terminating NUL on macOS, 108 on Linux and
// Windows), so the socket cannot live in the Syre home, whose path the user chooses: a
// deep home made a path syred could not listen on. The runtime directory's path depends
// only on the OS and the user, never on the home or the environment, so the daemon, the
// hub that dials it and `syred attach` run over SSH all compute the same one:
//
//	Linux, macOS, other Unix: /tmp/syre-<uid>, created 0700 and refused unless this
//	                           user owns it, it is a real directory and nobody else
//	                           can open it (CheckRuntimeDir)
//	Windows:                   %LOCALAPPDATA%\Syre\run (the known folder, not the
//	                           variable), with the owner-only DACL the old location had
//
// /tmp is not cleaned of live sockets: systemd-tmpfiles skips sockets that are in use
// and directories that are not empty, and macOS's periodic clean-tmps removes only
// regular files and empty directories.

// RuntimeDirName is the runtime directory's name under %LOCALAPPDATA%\Syre on Windows.
const RuntimeDirName = "run"

// MaxSocketPath is the longest AF_UNIX socket path goos accepts: sun_path is 104 bytes
// on macOS (and the BSDs) and 108 on Linux and Windows, each with a terminating NUL.
func MaxSocketPath(goos string) int {
	switch goos {
	case "linux", "windows":
		return 107
	}
	return 103
}

// SocketKey is the file name stem of the local socket of the daemon with workerID whose
// state directory is stateDir: 20 hex digits of the SHA-256 of both, so daemons that
// share a home (a container and its host) or a worker id (two homes) each get their
// own, and the path does not grow with the home's.
func SocketKey(stateDir, workerID string) string {
	dir := filepath.Clean(stateDir)
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		dir = strings.ToLower(dir) // the same directory, however it is spelled
	}
	sum := sha256.Sum256([]byte(dir + "\x00" + strings.ToLower(workerID)))
	return hex.EncodeToString(sum[:10])
}
