package chat

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/BryanSant/syre/internal/atomicfile"
	"github.com/BryanSant/syre/internal/auth/providers"
)

// An agent's own session file, moved to another machine with its chat (a machine switch,
// docs/design/agent-chat.md "Switching machines"): the agents that resume from a file the
// CLI keeps (claude and codex JSONL, the mock engine's) get the file where the new
// machine's CLI looks for it, so the chat resumes there with the same session id. Every
// other agent starts a new session there with a raw-tail replay of the conversation.
//
// A chat's agent keeps its files in its slot (<syred state>/sessions/<chat id>/<agent>),
// or, for an account in host-specific setup, in the user's own config folder.

// ErrNoSessionFile: the agent keeps no file for the session (it never ran a turn there,
// or the file is gone).
var ErrNoSessionFile = errors.New("the agent's session file is not on this machine")

// ErrSessionFileUnsupported: the agent does not resume from a file Syre can move.
var ErrSessionFileUnsupported = errors.New("the agent does not resume from a session file")

// MovesSessionFiles reports whether agent's sessions can follow a chat to another machine.
func MovesSessionFiles(agent string) bool {
	switch agent {
	case "claude", "codex", MockAgent:
		return true
	}
	return false
}

// SessionConfigDir is the folder agent keeps a chat's conversations under: the chat's slot
// on this machine, or the user's own config folder for a host-specific account.
func SessionConfigDir(agent, stateRoot, chatID string, hostSpecific bool) (string, error) {
	if !MovesSessionFiles(agent) {
		return "", ErrSessionFileUnsupported
	}
	if !hostSpecific {
		if strings.TrimSpace(chatID) == "" || strings.ContainsAny(chatID, `/\`) || chatID == "." || chatID == ".." {
			return "", fmt.Errorf("invalid chat id %q", chatID)
		}
		return providers.ConfigDir(agent, SlotDir(stateRoot, chatID)), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch agent {
	case "claude":
		if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
			return d, nil
		}
		return filepath.Join(home, ".claude"), nil
	case "codex":
		if d := os.Getenv("CODEX_HOME"); d != "" {
			return d, nil
		}
		return filepath.Join(home, ".codex"), nil
	}
	return "", ErrSessionFileUnsupported
}

// validSessionID refuses an id that could name a path.
func validSessionID(id string) bool {
	return id != "" && len(id) <= 200 && !strings.ContainsAny(id, `/\*?[]`) && id != "." && id != ".."
}

// FindSessionFile is the file agent keeps session id in under configDir, and its path
// relative to configDir (where it goes on another machine; claude's project folder, which
// names the chat's folder, is chosen again there).
func FindSessionFile(agent, configDir, id string) (path, rel string, err error) {
	if !validSessionID(id) {
		return "", "", fmt.Errorf("invalid session id %q", id)
	}
	var pattern string
	switch agent {
	case "claude":
		pattern = filepath.Join(configDir, "projects", "*", id+".jsonl")
	case "codex":
		pattern = filepath.Join(configDir, "sessions", "*", "*", "*", "rollout-*-"+id+".jsonl")
	case MockAgent:
		pattern = filepath.Join(configDir, "sessions", id+".jsonl")
	default:
		return "", "", ErrSessionFileUnsupported
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return "", "", err
	}
	var newest string
	var newestAt int64
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil && fi.Mode().IsRegular() && fi.ModTime().UnixNano() >= newestAt {
			newest, newestAt = m, fi.ModTime().UnixNano()
		}
	}
	if newest == "" {
		return "", "", ErrNoSessionFile
	}
	rel, err = filepath.Rel(configDir, newest)
	if err != nil {
		return "", "", err
	}
	return newest, filepath.ToSlash(rel), nil
}

// PlaceSessionFile writes the session file from r where agent looks for session id under
// configDir when the chat works in cwd: claude's project folder of cwd, codex's dated
// rollout folder (rel), the mock's sessions folder. It returns the path written.
func PlaceSessionFile(agent, configDir, cwd, id, rel string, r io.Reader) (string, error) {
	if !validSessionID(id) {
		return "", fmt.Errorf("invalid session id %q", id)
	}
	var dst string
	switch agent {
	case "claude":
		if strings.TrimSpace(cwd) == "" {
			return "", errors.New("claude keeps a session per folder: the chat names none")
		}
		dst = filepath.Join(configDir, "projects", claudeProjectDirName(cwd), id+".jsonl")
	case "codex":
		clean := filepath.Clean(filepath.FromSlash(rel))
		parts := strings.Split(filepath.ToSlash(clean), "/")
		if len(parts) != 5 || parts[0] != "sessions" || filepath.Base(clean) != parts[4] ||
			!strings.HasPrefix(parts[4], "rollout-") || !strings.HasSuffix(parts[4], "-"+id+".jsonl") {
			return "", fmt.Errorf("invalid codex session path %q", rel)
		}
		for _, p := range parts[1:4] {
			if p == "" || p == "." || p == ".." {
				return "", fmt.Errorf("invalid codex session path %q", rel)
			}
		}
		dst = filepath.Join(configDir, clean)
	case MockAgent:
		dst = filepath.Join(configDir, "sessions", id+".jsonl")
	default:
		return "", ErrSessionFileUnsupported
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".syre-session-*")
	if err != nil {
		return "", err
	}
	_, cerr := io.Copy(tmp, r)
	if err := errors.Join(cerr, tmp.Close()); err != nil {
		_ = os.Remove(tmp.Name()) // the copy's error is what is reported
		return "", err
	}
	if err := atomicfile.Replace(tmp.Name(), dst); err != nil {
		_ = os.Remove(tmp.Name()) // the rename's error is what is reported
		return "", err
	}
	return dst, nil
}

// sessionFileExists reports whether path is a regular file.
func sessionFileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}
