package question

import (
	"regexp"
	"strings"
)

// ProseStakes says how much rides on a prose question's answer. It is read in code from
// what the agent wrote (proseStakes); the classifier may raise it, never lower it.
// Elevated stakes make a prose question not reversible: autopilot leaves it with the
// user, for good or for the not-reversible timeout (autopilot.go, notReversible).
// docs/design/agent-chat.md, "Stakes".
type ProseStakes string

const (
	// ProseStakesRoutine: nothing in the ask says a yes is hard to take back.
	ProseStakesRoutine ProseStakes = "routine"
	// ProseStakesElevated: a yes could publish, destroy or spend something, or reach
	// outside the checkout.
	ProseStakesElevated ProseStakes = "elevated"
)

// proseStakesRule is one thing that raises the stakes of a prose question.
type proseStakesRule struct {
	name string
	re   *regexp.Regexp
	// except matches uses of the same words that raise nothing ("push back", "token
	// budget"); it is cut from the text before re is tried.
	except *regexp.Regexp
	// tail says the rule also reads the closing tail around the ask. The others read
	// only what a yes would agree to (the ask, the recommendation and the options): a
	// tail that reports "committed and pushed" before an unrelated question raises
	// nothing.
	tail bool
}

// proseStakesRules are tried in order; the first that matches names why the stakes are
// elevated.
var proseStakesRules = []proseStakesRule{
	{name: "force_push", tail: true, re: regexp.MustCompile(`(?i)\bforce[- ]?push|\bpush(?:es|ed|ing)?\b[^.\n]{0,40}(?:--force\b|\s-f\b)|--force-with-lease`)},
	{name: "reset_hard", tail: true, re: regexp.MustCompile(`(?i)\breset\s+--hard\b|\bclean\s+-[a-z]*f[a-z]*\b|\brm\s+-[a-z]*[rf][a-z]*\b|\bfilter-(?:branch|repo)\b`)},
	{name: "production", tail: true, re: regexp.MustCompile(`(?i)\bprod(?:uction)?\b|\blive\s+(?:site|server|servers|database|db|environment|system|traffic|users)\b`),
		except: regexp.MustCompile(`(?i)\bproduction[- ](?:ready|grade|quality|like)\b|\bnon[- ]prod(?:uction)?\b`)},
	{name: "credentials", tail: true, re: regexp.MustCompile(`(?i)\b(?:credentials?|secrets?|passwords?|passphrases?|api[- ]?keys?|private\s+keys?|ssh\s+keys?|signing\s+keys?|access\s+keys?|(?:auth|access|bearer|refresh|api|personal\s+access|oauth|github|npm|deploy)[- ]?tokens?|\.env)\b`)},
	{name: "push", re: regexp.MustCompile(`(?i)\bpush(?:es|ed|ing)?\b`), except: regexp.MustCompile(`(?i)\bpush(?:es|ed|ing)?\s+back\b|\bpush(?:es|ed|ing)?\s+(?:it|this|that|them)?\s*(?:down|up|out)\s+(?:the|a)\s+(?:stack|list|queue)\b`)},
	{name: "merge", re: regexp.MustCompile(`(?i)\bmerg(?:e|es|ed|ing)\b`)},
	{name: "deploy", re: regexp.MustCompile(`(?i)\b(?:re)?deploy(?:s|ed|ing|ment|ments)?\b|\broll(?:s|ed|ing)?\s?out\b|\bship(?:s|ped|ping)?\s+(?:it|this|that)\b`)},
	{name: "release", re: regexp.MustCompile(`(?i)\breleas(?:e|es|ed|ing)\b|\bcut(?:s|ting)?\s+(?:a|the)\s+(?:tag|version)\b|\btag(?:s|ged|ging)?\s+v?\d`),
		except: regexp.MustCompile(`(?i)\breleas(?:e|es|ed|ing)\s+(?:the\s+)?(?:lock|mutex|handle|resource|memory|buffer|connection)s?\b|\brelease\s+notes?\b`)},
	{name: "publish", re: regexp.MustCompile(`(?i)\bpublish(?:es|ed|ing)?\b`)},
	{name: "delete", re: regexp.MustCompile(`(?i)\b(?:delet(?:e|es|ed|ing|ion)|remov(?:e|es|ed|ing|al)|drop(?:s|ped|ping)?|wip(?:e|es|ed|ing)|purg(?:e|es|ed|ing)|truncat(?:e|es|ed|ing)|destroy(?:s|ed|ing)?|eras(?:e|es|ed|ing)|overwrit(?:e|es|ing|ten))\b`)},
	{name: "money", re: regexp.MustCompile(`(?i)\b(?:pay(?:s|ing)?|paid|payments?|purchas(?:e|es|ed|ing)|buy(?:s|ing)?|bill(?:s|ed|ing)|invoices?|spend(?:s|ing)?\s+(?:money|credits?|budget|\$)|upgrad(?:e|es|ed|ing)\s+(?:the\s+|your\s+|our\s+)?(?:plan|subscription|tier))\b|[$€£]\s?\d`),
		except: regexp.MustCompile(`(?i)\bpay(?:s|ing)?\s+(?:off|attention)\b`)},
	{name: "elevated_rights", re: regexp.MustCompile(`(?i)\bsudo\b|\bas\s+(?:root|administrator|admin)\b|\bsystem[- ]wide\b`)},
	{name: "outside_checkout", re: regexp.MustCompile(`(?:^|[\s"'(=:,])(?:~[/\\]|\$HOME\b|%USERPROFILE%|%APPDATA%|%PROGRAMFILES%|\.\.[/\\]|[A-Za-z]:[/\\]\w|/(?:etc|usr|var|home|root|opt|tmp|mnt|bin|sbin|lib|dev|proc|sys|Users|Library|Applications|System|Volumes)(?:/|\b))`)},
}

// proseStakes reads the stakes of a prose question in code. proposal is what a yes
// would agree to (the ask, the agent's recommendation and the options); tail is the
// closing tail around it; checkout, when known, is the directory the agent works in,
// whose own paths are not "outside the checkout". rule names what raised the stakes
// ("" when routine).
func proseStakes(proposal, tail, checkout string) (stakes ProseStakes, rule string) {
	proposal, tail = withoutCheckoutPaths(proposal, checkout), withoutCheckoutPaths(tail, checkout)
	for _, r := range proseStakesRules {
		texts := []string{proposal}
		if r.tail {
			texts = append(texts, tail)
		}
		for _, t := range texts {
			if r.except != nil {
				t = r.except.ReplaceAllString(t, " ")
			}
			if r.re.MatchString(t) {
				return ProseStakesElevated, r.name
			}
		}
	}
	return ProseStakesRoutine, ""
}

// withoutCheckoutPaths is text with the checkout's own absolute paths made relative.
func withoutCheckoutPaths(text, checkout string) string {
	checkout = strings.TrimRight(strings.TrimSpace(checkout), `/\`)
	if len(checkout) < 3 {
		return text
	}
	for _, c := range []string{checkout, strings.ReplaceAll(checkout, `\`, "/"), strings.ReplaceAll(checkout, "/", `\`)} {
		text = strings.ReplaceAll(text, c+"/", "")
		text = strings.ReplaceAll(text, c+`\`, "")
		text = strings.ReplaceAll(text, c, ".")
	}
	return text
}

// raiseProseStakes is the higher of two stakes: either saying elevated makes it so.
func raiseProseStakes(a, b ProseStakes) ProseStakes {
	if a == ProseStakesElevated || b == ProseStakesElevated {
		return ProseStakesElevated
	}
	return ProseStakesRoutine
}

// proseMatchStakes is the stakes of match m as code reads them: from ask (the whole
// sentence that asks; m.Prompt may be clipped), the recommendation and the options, and
// from the tail the match was found in.
func proseMatchStakes(ask string, m proseMatch, tail, checkout string) ProseStakes {
	parts := []string{ask, m.Prompt, m.Recommendation}
	for _, o := range m.Options {
		parts = append(parts, o.Label)
	}
	stakes, _ := proseStakes(strings.Join(parts, "\n"), tail, checkout)
	return stakes
}
