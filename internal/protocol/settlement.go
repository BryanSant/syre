package protocol

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// MaxSettlementRunes caps SessionActivity.Settlement (the last paragraph of an agent
// session's turn reply, shown on Live Work done rows and in their hover tooltip).
const MaxSettlementRunes = 600

// MaxObservedReplyTailRunes caps ExternalSessionPayload.LastReplyTail (the raw closing
// tail of an observed session's latest assistant reply, used for prose-question detection
// and shown as decision context in the Decisions dialog).
const MaxObservedReplyTailRunes = 16000

// ObservedReplyTail is the closing tail of an observed session's reply as
// ExternalSessionPayload.LastReplyTail carries it: trimmed, and its last
// MaxObservedReplyTailRunes runes when longer, starting at a line start so no line is
// cut in two. syred sends it and the hub applies it again to what it receives, so the
// cap holds for any worker; a tail already within the cap comes back unchanged.
func ObservedReplyTail(reply string) string {
	reply = strings.TrimSpace(reply)
	if utf8.RuneCountInString(reply) <= MaxObservedReplyTailRunes {
		return reply
	}
	runes := []rune(reply)
	tail := string(runes[len(runes)-MaxObservedReplyTailRunes:])
	if nl := strings.IndexByte(tail, '\n'); nl >= 0 && nl < len(tail)-1 {
		tail = tail[nl+1:]
	}
	return strings.TrimSpace(tail)
}

var (
	mdImageRe   = regexp.MustCompile(`!\[([^\]]*)\]\([^)]+\)`)
	mdLinkRe    = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	mdBoldRe    = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	mdStrikeRe  = regexp.MustCompile(`~~([^~]+)~~`)
	mdCodeRe    = regexp.MustCompile("`([^`]+)`")
	mdHeadingRe = regexp.MustCompile(`^#{1,6}\s+`)
	mdQuoteRe   = regexp.MustCompile(`^>\s?`)
	mdListRe    = regexp.MustCompile(`^(\s*([-*+•]|\d+[.)])\s+)`)
	mdHRRe      = regexp.MustCompile(`^([-*_]\s*){3,}$`)
)

// ExtractLastParagraph returns the final prose paragraph of an agent reply, lightly
// stripped of Markdown formatting and capped at maxRunes (default MaxSettlementRunes).
// Trailing fenced code blocks and horizontal rules are skipped in favour of the preceding
// prose paragraph when one exists; if the entire reply is a code block, its inner text is
// used as a fallback.
func ExtractLastParagraph(text string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = MaxSettlementRunes
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}

	type block struct {
		lines []string
		code  bool
	}

	rawLines := strings.Split(text, "\n")
	var blocks []block
	var cur []string
	inFence := false
	fenceChar := byte(0)

	flush := func(code bool) {
		if len(cur) > 0 {
			blocks = append(blocks, block{lines: cur, code: code})
			cur = nil
		}
	}

	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
				flush(false)
				inFence = true
				fenceChar = trimmed[0]
				cur = append(cur, line)
				continue
			}
			if trimmed == "" {
				flush(false)
				continue
			}
			cur = append(cur, line)
		} else {
			cur = append(cur, line)
			if len(trimmed) >= 3 && trimmed[0] == fenceChar && strings.TrimLeft(trimmed, string(fenceChar)) == "" {
				flush(true)
				inFence = false
				fenceChar = 0
			}
		}
	}
	flush(inFence)

	// Pick the last non-empty prose block (skipping horizontal rules and fenced code blocks).
	var chosen *block
	var fallbackCode *block
	for i := len(blocks) - 1; i >= 0; i-- {
		b := &blocks[i]
		if b.code {
			if fallbackCode == nil {
				fallbackCode = b
			}
			continue
		}
		if isOnlyHR(b.lines) {
			continue
		}
		chosen = b
		break
	}
	if chosen == nil {
		chosen = fallbackCode
	}
	if chosen == nil {
		return ""
	}

	var out string
	if chosen.code {
		out = cleanCodeBlock(chosen.lines)
	} else {
		out = cleanProseBlock(chosen.lines)
	}
	return truncateSettlement(out, maxRunes)
}

func isOnlyHR(lines []string) bool {
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" && !mdHRRe.MatchString(t) {
			return false
		}
	}
	return true
}

func cleanCodeBlock(lines []string) string {
	var body []string
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if i == 0 && (strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~")) {
			continue
		}
		if i == len(lines)-1 && (strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~")) {
			continue
		}
		if t != "" {
			body = append(body, t)
		}
	}
	return strings.Join(body, "\n")
}

func cleanProseBlock(lines []string) string {
	hasList := false
	cleaned := make([]string, 0, len(lines))
	for _, raw := range lines {
		l := strings.TrimSpace(raw)
		if l == "" || mdHRRe.MatchString(l) {
			continue
		}
		l = mdQuoteRe.ReplaceAllString(l, "")
		l = mdHeadingRe.ReplaceAllString(l, "")
		if mdListRe.MatchString(l) {
			hasList = true
		}
		l = cleanInlineMarkdown(l)
		l = strings.TrimSpace(l)
		if l != "" {
			cleaned = append(cleaned, l)
		}
	}
	if len(cleaned) == 0 {
		return ""
	}
	if hasList {
		// Preserve line breaks between list items (and any short lead-in line).
		return strings.Join(cleaned, "\n")
	}
	// Collapse soft-wrapped prose lines into one flowing paragraph so tooltips wrap naturally.
	return strings.Join(strings.Fields(strings.Join(cleaned, " ")), " ")
}

func cleanInlineMarkdown(s string) string {
	s = mdImageRe.ReplaceAllString(s, "$1")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = mdBoldRe.ReplaceAllString(s, "$1")
	s = mdStrikeRe.ReplaceAllString(s, "$1")
	s = mdCodeRe.ReplaceAllString(s, "$1")
	return s
}

func truncateSettlement(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	cut := maxRunes - 1
	// Prefer a word boundary within the last ~20% of the cap so words aren't chopped mid-letter.
	minCut := cut * 4 / 5
	for i := cut; i >= minCut; i-- {
		if r[i] == ' ' || r[i] == '\n' || r[i] == '\t' {
			cut = i
			break
		}
	}
	return strings.TrimRight(string(r[:cut]), " \t\n.,;:-") + "…"
}
