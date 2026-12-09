// Package redact removes credentials from text that leaves a machine (engine stderr,
// error messages, pipeline, deploy, check and runbook output) and cuts that output to
// the tail a report carries.
package redact

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// secretPatterns match credentials that commonly leak into CLI stderr and error text.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`(?i)([?&](?:key|api_key|apikey|access_token|refresh_token|token|code)=)[^&\s"']+`),
	regexp.MustCompile(`(?i)(\b(?:api_?key|access_token|refresh_token|id_token|token|secret|password)=)[^&\s"']{4,}`),
	regexp.MustCompile(`(?i)((?:x-goog-api-key|x-api-key|authorization|api[_-]?key|access[_-]?token|refresh[_-]?token|client[_-]?secret|password)["']?\s*[:=]\s*["']?)[^\s"',}]{4,}`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}`),
	regexp.MustCompile(`\bxai-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}`),
	regexp.MustCompile(`\bya29\.[0-9A-Za-z_-]{20,}`),
	regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), // JWT
}

// Mark replaces each redacted value.
const Mark = "[REDACTED]"

// Secrets removes the given secret values and anything that looks like a credential.
func Secrets(s string, secrets ...string) string {
	// Longest first: a secret that contains a shorter one is removed whole, not left
	// with the rest of it showing around the shorter one's mark.
	vals := make([]string, 0, len(secrets))
	for _, sec := range secrets {
		if sec = strings.TrimSpace(sec); len(sec) >= 6 {
			vals = append(vals, sec)
		}
	}
	slices.SortFunc(vals, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, sec := range vals {
		s = strings.ReplaceAll(s, sec, Mark)
	}
	for _, re := range secretPatterns {
		if re.NumSubexp() > 0 {
			s = re.ReplaceAllString(s, "${1}"+Mark)
		} else {
			s = re.ReplaceAllString(s, Mark)
		}
	}
	return s
}

// Values removes each of values (a secret set's values) of 4 bytes or more, longest
// first as the hub does, then anything that looks like a credential (Secrets).
func Values(s string, values []string) string {
	vs := slices.Clone(values)
	slices.SortFunc(vs, func(a, b string) int { return len(b) - len(a) })
	for _, v := range vs {
		if len(v) >= 4 {
			s = strings.ReplaceAll(s, v, Mark)
		}
	}
	return Secrets(s)
}

// Tail is the end of command output s that a report carries: at most max bytes,
// starting on a line when one starts in it, and on a whole rune.
func Tail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[len(s)-max:]
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
		s = s[i+1:]
	}
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

var secretEnvKey = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSWORD|PASSWD|API_?KEY|CREDENTIAL|AUTH)`)

// EnvSecrets returns the values of env entries whose names look secret.
func EnvSecrets(env map[string]string) []string {
	var out []string
	for k, v := range env {
		if v != "" && secretEnvKey.MatchString(k) {
			out = append(out, v)
		}
	}
	return out
}
