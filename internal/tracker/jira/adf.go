package jira

import (
	"regexp"
	"strings"
)

// Jira Cloud's descriptions are Atlassian Document Format (ADF), a JSON tree. Syre's
// issue bodies are plain text, so a description is read as text (paragraphs, headings,
// lists as "- " lines, code blocks, line breaks) and written as one paragraph per
// blank-line-separated block of the text, its lines joined by hard breaks. Text Syre
// wrote reads back unchanged; a person's rich formatting reads as its text.

// adfNode is one node of an ADF document.
type adfNode struct {
	Type    adfType        `json:"type"`
	Version int            `json:"version,omitzero"`
	Text    string         `json:"text,omitempty"`
	Attrs   map[string]any `json:"attrs,omitempty"`
	Content []adfNode      `json:"content,omitempty"`
}

// adfType is an ADF node's type: the ones Syre renders; any other is read as its text.
type adfType string

const (
	adfDoc         adfType = "doc"
	adfParagraph   adfType = "paragraph"
	adfHeading     adfType = "heading"
	adfText        adfType = "text"
	adfHardBreak   adfType = "hardBreak"
	adfBulletList  adfType = "bulletList"
	adfOrderedList adfType = "orderedList"
	adfListItem    adfType = "listItem"
	adfCodeBlock   adfType = "codeBlock"
	adfRule        adfType = "rule"
	adfMention     adfType = "mention"
	adfEmoji       adfType = "emoji"
	adfInlineCard  adfType = "inlineCard"
)

// adfToText renders a description as plain text ("" for none).
func adfToText(doc *adfNode) string {
	if doc == nil {
		return ""
	}
	return strings.TrimSpace(strings.Join(blocks(doc.Content), "\n\n"))
}

// blocks renders block nodes, one string each (empty ones dropped).
func blocks(nodes []adfNode) []string {
	var out []string
	for _, n := range nodes {
		if s := block(n); strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func block(n adfNode) string {
	switch n.Type {
	case adfParagraph, adfHeading, adfCodeBlock:
		return inline(n.Content)
	case adfBulletList, adfOrderedList:
		var lines []string
		for _, item := range n.Content {
			text := strings.Join(blocks(item.Content), "\n")
			lines = append(lines, "- "+strings.ReplaceAll(text, "\n", "\n  "))
		}
		return strings.Join(lines, "\n")
	case adfRule:
		return "---"
	case adfText, adfHardBreak, adfMention, adfEmoji, adfInlineCard:
		return inline([]adfNode{n})
	case adfDoc, adfListItem:
		return strings.Join(blocks(n.Content), "\n\n")
	}
	// A node Syre does not know (a panel, a quote, a table): its blocks, else its text.
	if b := blocks(n.Content); len(b) > 0 {
		return strings.Join(b, "\n\n")
	}
	return inline(n.Content)
}

// inline renders inline nodes as text.
func inline(nodes []adfNode) string {
	var b strings.Builder
	for _, n := range nodes {
		switch n.Type {
		case adfText:
			b.WriteString(n.Text)
		case adfHardBreak:
			b.WriteString("\n")
		case adfMention, adfEmoji:
			b.WriteString(attr(n, "text", "shortName"))
		case adfInlineCard:
			b.WriteString(attr(n, "url"))
		case adfDoc, adfParagraph, adfHeading, adfBulletList, adfOrderedList, adfListItem, adfCodeBlock, adfRule:
			b.WriteString(block(n))
		default:
			b.WriteString(n.Text)
			b.WriteString(inline(n.Content))
		}
	}
	return b.String()
}

// attr is the first of keys that n's attrs hold as a string.
func attr(n adfNode, keys ...string) string {
	for _, k := range keys {
		if s, ok := n.Attrs[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

var blankLines = regexp.MustCompile(`\n[ \t]*\n\s*`)

// textToADF writes plain text as a document: a paragraph per block, hard breaks between
// its lines. Nil for empty text.
func textToADF(text string) *adfNode {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if text == "" {
		return nil
	}
	doc := &adfNode{Type: adfDoc, Version: 1}
	for _, blk := range blankLines.Split(text, -1) {
		p := adfNode{Type: adfParagraph}
		for i, line := range strings.Split(blk, "\n") {
			if i > 0 {
				p.Content = append(p.Content, adfNode{Type: adfHardBreak})
			}
			if line != "" {
				p.Content = append(p.Content, adfNode{Type: adfText, Text: line})
			}
		}
		doc.Content = append(doc.Content, p)
	}
	return doc
}
