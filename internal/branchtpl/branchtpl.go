// Package branchtpl renders the branch name Syre suggests for a work item from a
// template with substitutions (SYR-3XZER), such as "{type}/{ref}-{slug}" or
// "{user}/{ref}". A project's template wins over the fleet's; with neither, callers keep
// their own default. The web UI mirrors Render (web/src/shared/work-context/
// branch-template.ts); both are tested against the same cases.
package branchtpl

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/textutil"
)

// Vars are the values a template can use. Empty ones drop out, with the separators
// around them.
type Vars struct {
	Type    string    // feat, bug or chore, from the issue's kind
	Ref     string    // the issue's ID as people know it (SYR-A1B23), else its SID
	SID     string    // Syre's own issue ID (ia1b2c)
	Slug    string    // a short slug of the title
	User    string    // the user starting the work
	Project string    // a slug of the project's name
	Date    time.Time // the issue's creation day (stable, so a branch can be found again)
}

// Names are the substitutions, in the order the UI lists them.
var Names = []string{"type", "ref", "sid", "slug", "user", "project", "date"}

var varRe = regexp.MustCompile(`\{([^{}]*)\}`)

// Validate reports a template that names an unknown substitution or has unbalanced
// braces. "" is valid (no template).
func Validate(tpl string) error {
	if strings.Count(tpl, "{") != strings.Count(tpl, "}") {
		return fmt.Errorf("branch template %q has unbalanced braces", tpl)
	}
	for _, m := range varRe.FindAllStringSubmatch(tpl, -1) {
		if !slices.Contains(Names, m[1]) {
			return fmt.Errorf("branch template %q: unknown {%s}; use %s", tpl, m[1], "{"+strings.Join(Names, "}, {")+"}")
		}
	}
	if len(tpl) > 200 {
		return fmt.Errorf("branch template is longer than 200 characters")
	}
	return nil
}

// Render fills tpl and makes the result a valid git branch name. "" when tpl is empty or
// renders to nothing (the caller falls back to its default).
func Render(tpl string, v Vars) string {
	if strings.TrimSpace(tpl) == "" {
		return ""
	}
	date := ""
	if !v.Date.IsZero() {
		date = v.Date.Format("2006-01-02")
	}
	vals := map[string]string{
		"type": v.Type, "ref": v.Ref, "sid": v.SID, "slug": v.Slug,
		"user": v.User, "project": v.Project, "date": date,
	}
	out := varRe.ReplaceAllStringFunc(tpl, func(m string) string {
		return clean(vals[m[1:len(m)-1]])
	})
	return Sanitize(out)
}

// clean makes a value safe inside one path component: no slashes or ref-breaking
// characters of its own.
func clean(s string) string {
	s = strings.TrimSpace(s)
	s = badChars.ReplaceAllString(s, "-")
	return strings.ReplaceAll(s, "/", "-")
}

var (
	badChars  = regexp.MustCompile(`[\x00-\x20\x7f~^:?*\[\\]+|@\{|\.\.+`)
	dashRuns  = regexp.MustCompile(`-{2,}`)
	slashRuns = regexp.MustCompile(`/{2,}`)
)

// Sanitize turns s into a valid git branch name (git check-ref-format): no spaces or
// ~^:?*[\ characters, no "..", "@{" or "//", no component that starts with "." or
// ends with ".lock", nothing that ends with "." or "/". Empty components, and the
// dashes left by empty substitutions, drop out.
func Sanitize(s string) string {
	s = badChars.ReplaceAllString(s, "-")
	s = slashRuns.ReplaceAllString(s, "/")
	s = dashRuns.ReplaceAllString(s, "-")
	var parts []string
	for _, p := range strings.Split(s, "/") {
		p = strings.Trim(p, "-_.")
		for strings.HasSuffix(p, ".lock") {
			p = strings.Trim(strings.TrimSuffix(p, ".lock"), "-_.")
		}
		if p != "" {
			parts = append(parts, p)
		}
	}
	out := strings.Join(parts, "/")
	if len(out) > 120 {
		out = strings.Trim(textutil.TruncateBytes(out, 120), "-_./")

	}
	if out == "@" {
		return ""
	}
	return out
}
