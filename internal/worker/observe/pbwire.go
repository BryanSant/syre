package observe

// A schema-less protobuf wire reader for agents' undocumented records (agy's steps,
// cursor-agent's root blob). Field numbers aren't a public contract: callers take what
// parses and treat anything else as absent.

// pbValue is one field occurrence: Bytes for length-delimited fields, Int for varints
// (fixed 32/64-bit fields are skipped).
type pbValue struct {
	Bytes []byte
	Int   uint64
	isLen bool
}

// pbEach calls fn for each top-level field of b, stopping at the first malformed byte.
func pbEach(b []byte, fn func(num uint64, v pbValue)) {
	for i := 0; i < len(b); {
		key, n := uvarint(b[i:])
		if n <= 0 || key>>3 == 0 {
			return
		}
		i += n
		switch key & 7 {
		case 0:
			x, n := uvarint(b[i:])
			if n <= 0 {
				return
			}
			i += n
			fn(key>>3, pbValue{Int: x})
		case 1:
			i += 8
		case 5:
			i += 4
		case 2:
			l, n := uvarint(b[i:])
			if n <= 0 || uint64(len(b)-i-n) < l {
				return
			}
			i += n
			fn(key>>3, pbValue{Bytes: b[i : i+int(l)], isLen: true})
			i += int(l)
		default:
			return
		}
		if i > len(b) {
			return
		}
	}
}

// pbAll returns every value at the field path (repeated fields at any level fan out).
func pbAll(b []byte, path ...uint64) []pbValue {
	cur := []pbValue{{Bytes: b, isLen: true}}
	for _, num := range path {
		var next []pbValue
		for _, v := range cur {
			if !v.isLen {
				continue
			}
			pbEach(v.Bytes, func(n uint64, x pbValue) {
				if n == num {
					next = append(next, x)
				}
			})
		}
		cur = next
	}
	return cur
}

// pbBytes is the first length-delimited value at the path (nil when absent).
func pbBytes(b []byte, path ...uint64) []byte {
	for _, v := range pbAll(b, path...) {
		if v.isLen {
			return v.Bytes
		}
	}
	return nil
}

// pbString is pbBytes as a string.
func pbString(b []byte, path ...uint64) string { return string(pbBytes(b, path...)) }

// pbInt is the first varint at the path (0 when absent).
func pbInt(b []byte, path ...uint64) uint64 {
	for _, v := range pbAll(b, path...) {
		if !v.isLen {
			return v.Int
		}
	}
	return 0
}
