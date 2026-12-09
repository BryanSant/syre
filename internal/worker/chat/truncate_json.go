package chat

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/BryanSant/syre/internal/textutil"
	"github.com/BryanSant/syre/internal/worker/drivers"
)

const jsonCutMarker = "…"

// TruncateJSON shortens s to at most max bytes while keeping valid JSON parseable.
// When s is valid JSON and longer than max, it compacts whitespace and cuts inside
// the longest string values (marking each cut with "…") so keys, numbers, booleans
// and structure stay intact; if containers alone exceed max, it trims trailing items
// or keys from the largest containers. Non-JSON inputs fall back to ccTruncate.
func TruncateJSON(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 0 {
		return ""
	}
	root, ok := parseJSONNode(s)
	if !ok {
		return textutil.EllipsizeBytes(s, max)
	}
	if root.size() <= max {
		return root.marshal()
	}
	shrinkJSONContainers(&root, max)
	if root.size() > max {
		truncateJSONStrings(&root, max)
	}
	if root.size() > max && root.kind != '{' && root.kind != '[' && root.kind != '"' {
		if max >= 4 {
			root.raw = []byte("null")
		} else {
			root.raw = []byte("0")
		}
	}
	return root.marshal()
}

type jsonNode struct {
	kind  jsontext.Kind
	raw   []byte
	items []jsonNode
	pairs []jsonPair
}

type jsonPair struct {
	key   []byte
	value jsonNode
}

func parseJSONNode(s string) (jsonNode, bool) {
	dec := jsontext.NewDecoder(strings.NewReader(s), drivers.AgentDecodeOpts)
	n, ok := readJSONNode(dec)
	if !ok {
		return jsonNode{}, false
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return jsonNode{}, false
	}
	return n, true
}

func readJSONNode(dec *jsontext.Decoder) (jsonNode, bool) {
	k := dec.PeekKind()
	switch k {
	case '{':
		if _, err := dec.ReadToken(); err != nil {
			return jsonNode{}, false
		}
		var pairs []jsonPair
		for dec.PeekKind() != '}' {
			keyRaw, err := dec.ReadValue()
			if err != nil {
				return jsonNode{}, false
			}
			key := bytes.Clone(keyRaw)
			val, ok := readJSONNode(dec)
			if !ok {
				return jsonNode{}, false
			}
			pairs = append(pairs, jsonPair{key: key, value: val})
		}
		if _, err := dec.ReadToken(); err != nil {
			return jsonNode{}, false
		}
		return jsonNode{kind: '{', pairs: pairs}, true
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return jsonNode{}, false
		}
		var items []jsonNode
		for dec.PeekKind() != ']' {
			item, ok := readJSONNode(dec)
			if !ok {
				return jsonNode{}, false
			}
			items = append(items, item)
		}
		if _, err := dec.ReadToken(); err != nil {
			return jsonNode{}, false
		}
		return jsonNode{kind: '[', items: items}, true
	case '"', '0', 't', 'f', 'n':
		raw, err := dec.ReadValue()
		if err != nil {
			return jsonNode{}, false
		}
		return jsonNode{kind: k, raw: bytes.Clone(raw)}, true
	default:
		return jsonNode{}, false
	}
}

// minTruncatedStringLen is the byte length of `"…"`, the shortest cut string token.
const minTruncatedStringLen = len(`"` + jsonCutMarker + `"`)

func (n *jsonNode) size() int {
	switch n.kind {
	case '{':
		total := 2 // {}
		for i := range n.pairs {
			if i > 0 {
				total++ // ,
			}
			total += len(n.pairs[i].key) + 1 + n.pairs[i].value.size() // key:val
		}
		return total
	case '[':
		total := 2 // []
		for i := range n.items {
			if i > 0 {
				total++ // ,
			}
			total += n.items[i].size()
		}
		return total
	default:
		return len(n.raw)
	}
}

// minSize is the compacted byte length of n if every string value longer than
// floor were shortened to floor bytes.
func (n *jsonNode) minSize(floor int) int {
	switch n.kind {
	case '{':
		total := 2
		for i := range n.pairs {
			if i > 0 {
				total++
			}
			total += len(n.pairs[i].key) + 1 + n.pairs[i].value.minSize(floor)
		}
		return total
	case '[':
		total := 2
		for i := range n.items {
			if i > 0 {
				total++
			}
			total += n.items[i].minSize(floor)
		}
		return total
	case '"':
		return min(len(n.raw), floor)
	default:
		return len(n.raw)
	}
}

func (n *jsonNode) marshal() string {
	var b bytes.Buffer
	b.Grow(n.size())
	n.writeTo(&b)
	return b.String()
}

func (n *jsonNode) writeTo(b *bytes.Buffer) {
	switch n.kind {
	case '{':
		b.WriteByte('{')
		for i := range n.pairs {
			if i > 0 {
				b.WriteByte(',')
			}
			b.Write(n.pairs[i].key)
			b.WriteByte(':')
			n.pairs[i].value.writeTo(b)
		}
		b.WriteByte('}')
	case '[':
		b.WriteByte('[')
		for i := range n.items {
			if i > 0 {
				b.WriteByte(',')
			}
			n.items[i].writeTo(b)
		}
		b.WriteByte(']')
	default:
		b.Write(n.raw)
	}
}

func (n *jsonNode) collectStrings(out *[]*jsonNode) {
	switch n.kind {
	case '"':
		*out = append(*out, n)
	case '{':
		for i := range n.pairs {
			n.pairs[i].value.collectStrings(out)
		}
	case '[':
		for i := range n.items {
			n.items[i].collectStrings(out)
		}
	}
}

// shrinkJSONContainers trims trailing items/pairs from oversized arrays and objects
// only when string truncation alone cannot fit in max. When trimming is needed, it
// first aims to leave short strings (up to 64 bytes) intact so fields like file_path
// survive, falling back to minTruncatedStringLen if needed.
func shrinkJSONContainers(root *jsonNode, max int) {
	if root.minSize(minTruncatedStringLen) <= max {
		return
	}
	if softFloor := min(max/8, 64); softFloor > minTruncatedStringLen {
		shrinkJSONContainersFloor(root, max, softFloor)
	}
	shrinkJSONContainersFloor(root, max, minTruncatedStringLen)
}

func shrinkJSONContainersFloor(root *jsonNode, max, floor int) {
	for {
		excess := root.minSize(floor) - max
		if excess <= 0 {
			return
		}
		target := pickContainerToTrim(root, floor)
		if target == nil {
			return
		}
		switch target.kind {
		case '[':
			for len(target.items) > 0 && excess > 0 {
				last := len(target.items) - 1
				saved := target.items[last].minSize(floor)
				if last > 0 {
					saved++ // comma
				}
				target.items = target.items[:last]
				excess -= saved
			}
		case '{':
			for len(target.pairs) > 0 && excess > 0 {
				last := len(target.pairs) - 1
				saved := len(target.pairs[last].key) + 1 + target.pairs[last].value.minSize(floor)
				if last > 0 {
					saved++ // comma
				}
				target.pairs = target.pairs[:last]
				excess -= saved
			}
		}
	}
}

// pickContainerToTrim descends into a dominant child container when one accounts for
// at least half of cur's minSize, so e.g. {"file_path":"…","edits":[...200...]} trims
// edits rather than dropping file_path.
func pickContainerToTrim(cur *jsonNode, floor int) *jsonNode {
	for {
		curMin := cur.minSize(floor)
		var best *jsonNode
		bestMin := 0
		switch cur.kind {
		case '{':
			for i := range cur.pairs {
				ch := &cur.pairs[i].value
				if ch.hasElements() {
					if m := ch.minSize(floor); m > bestMin {
						best, bestMin = ch, m
					}
				}
			}
		case '[':
			for i := range cur.items {
				ch := &cur.items[i]
				if ch.hasElements() {
					if m := ch.minSize(floor); m > bestMin {
						best, bestMin = ch, m
					}
				}
			}
		default:
			return nil
		}
		if best != nil && bestMin*2 >= curMin {
			cur = best
			continue
		}
		if !cur.hasElements() {
			return nil
		}
		return cur
	}
}

func (n *jsonNode) hasElements() bool {
	return (n.kind == '[' && len(n.items) > 0) || (n.kind == '{' && len(n.pairs) > 0)
}

// truncateJSONStrings water-fills string values so the longest strings are cut first
// while shorter strings (such as file paths and descriptions) stay intact.
func truncateJSONStrings(root *jsonNode, max int) {
	excess := root.size() - max
	if excess <= 0 {
		return
	}
	var strs []*jsonNode
	root.collectStrings(&strs)
	if len(strs) == 0 {
		return
	}
	maxStrLen := 0
	for _, s := range strs {
		if len(s.raw) > maxStrLen {
			maxStrLen = len(s.raw)
		}
	}
	if maxStrLen <= minTruncatedStringLen {
		if root.kind == '"' && max >= 2 && len(root.raw) > max {
			root.raw = []byte(`""`)
		}
		return
	}
	lo, hi := minTruncatedStringLen, maxStrLen
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if stringSavings(strs, mid) >= excess {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	for _, s := range strs {
		if len(s.raw) > lo {
			s.raw = truncateJSONStringToken(s.raw, lo)
		}
	}
}

func stringSavings(strs []*jsonNode, cap int) int {
	saved := 0
	for _, s := range strs {
		if len(s.raw) > cap {
			saved += len(s.raw) - cap
		}
	}
	return saved
}

// truncateJSONStringToken shortens a JSON string token raw to at most maxEncoded bytes,
// keeping valid UTF-8 and JSON escaping, and appending jsonCutMarker before the closing quote.
func truncateJSONStringToken(raw []byte, maxEncoded int) []byte {
	if len(raw) <= maxEncoded {
		return raw
	}
	if maxEncoded < minTruncatedStringLen {
		if maxEncoded >= 2 {
			return []byte(`""`)
		}
		return raw[:maxEncoded]
	}
	var s string
	if err := json.Unmarshal(raw, &s, drivers.AgentDecodeOpts); err != nil {
		return []byte(`"` + jsonCutMarker + `"`)
	}
	budget := maxEncoded - minTruncatedStringLen // bytes available for encoded prefix
	buf := make([]byte, 0, maxEncoded)
	buf = append(buf, '"')
	used := 0
	cut := false
	for _, r := range s {
		n := jsonRuneEncodedLen(r)
		if used+n > budget {
			cut = true
			break
		}
		buf = appendJSONRune(buf, r)
		used += n
	}
	if cut {
		buf = append(buf, jsonCutMarker...)
	}
	buf = append(buf, '"')
	return buf
}

func jsonRuneEncodedLen(r rune) int {
	switch r {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2
	}
	if r < 0x20 {
		return 6 // \u00xx
	}
	return utf8.RuneLen(r)
}

const hexDigits = "0123456789abcdef"

func appendJSONRune(dst []byte, r rune) []byte {
	switch r {
	case '"':
		return append(dst, '\\', '"')
	case '\\':
		return append(dst, '\\', '\\')
	case '\b':
		return append(dst, '\\', 'b')
	case '\f':
		return append(dst, '\\', 'f')
	case '\n':
		return append(dst, '\\', 'n')
	case '\r':
		return append(dst, '\\', 'r')
	case '\t':
		return append(dst, '\\', 't')
	}
	if r < 0x20 {
		return append(dst, '\\', 'u', '0', '0', hexDigits[r>>4], hexDigits[r&0xf])
	}
	return utf8.AppendRune(dst, r)
}
