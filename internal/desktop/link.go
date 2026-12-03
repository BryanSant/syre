package desktop

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"

	"github.com/BryanSant/syre/internal/executil"
	"strings"
)

// EnvApp is set in the environment of the `syre open --json` the app runs: a syre open
// that sees it never starts the app itself.
const EnvApp = "SYRE_APP"

// Link is what `syre open --json` prints: a single-use sign-in link and the hub's
// origin, the only origin the app's window shows.
type Link struct {
	URL    string `json:"url"`
	Origin string `json:"origin"`
}

// OriginOf is the scheme://host[:port] of an http(s) URL ("" for anything else).
func OriginOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// ParseLink reads `syre open --json` output: the last line that parses as a Link.
func ParseLink(out []byte) (Link, error) {
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		var l Link
		if json.Unmarshal(bytes.TrimSpace(lines[i]), &l) == nil && l.URL != "" {
			if l.Origin == "" {
				l.Origin = OriginOf(l.URL)
			}
			if l.Origin == "" || OriginOf(l.URL) != l.Origin {
				return Link{}, fmt.Errorf("sign-in link %q is not on %q", l.URL, l.Origin)
			}
			return l, nil
		}
	}
	return Link{}, errors.New("syre open printed no sign-in link")
}

// SignIn runs `<syre> open --json` (it starts the hub and syred when needed) and
// returns its link. stderr carries syre open's error, if any.
func SignIn(ctx context.Context, syre string) (Link, error) {
	cmd := executil.CommandContext(ctx, syre, "open", "--json")
	cmd.Env = append(os.Environ(), EnvApp+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	hideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return Link{}, fmt.Errorf("syre open: %s", msg)
		}
		return Link{}, fmt.Errorf("syre open: %w", err)
	}
	return ParseLink(out)
}
