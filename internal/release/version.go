package release

import (
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Normalize strips a leading "v" and spaces ("v0.6.0" -> "0.6.0").
func Normalize(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "v")
}

var releaseVersionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.]+)?$`)

// gitDescribeRE matches what `git describe` adds past a tag: -<n>-g<hash>, -dirty.
var gitDescribeRE = regexp.MustCompile(`-[0-9]+-g[0-9a-f]{4,}|-dirty|SNAPSHOT`)

// Updatable reports whether a build version is a release the updater may replace:
// not "dev", not a build from a work tree (`git describe` past a tag, dirty) and not a
// goreleaser snapshot. SYRE_UPDATE_ANY_BUILD=1 lets any build update (testing the
// updater with a local build).
func Updatable(v string) bool {
	if os.Getenv("SYRE_UPDATE_ANY_BUILD") == "1" {
		return Normalize(v) != ""
	}
	v = Normalize(v)
	return releaseVersionRE.MatchString(v) && !gitDescribeRE.MatchString(v)
}

// Compare orders two versions: -1 when a < b, 0 when equal, 1 when a > b. Numeric
// major.minor.patch first; a pre-release (0.6.0-rc1) is below its release; two
// pre-releases compare by their dot-separated identifiers (numbers numerically).
// Anything unparsable sorts below everything parsable.
func Compare(a, b string) int {
	a, b = Normalize(a), Normalize(b)
	if a == b {
		return 0
	}
	an, ap, aok := split(a)
	bn, bp, bok := split(b)
	switch {
	case !aok && !bok:
		return strings.Compare(a, b)
	case !aok:
		return -1
	case !bok:
		return 1
	}
	for i := range 3 {
		if an[i] != bn[i] {
			if an[i] < bn[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case ap == bp:
		return 0
	case ap == "":
		return 1
	case bp == "":
		return -1
	}
	return comparePre(ap, bp)
}

func split(v string) (nums [3]int, pre string, ok bool) {
	core := v
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		core, pre = v[:i], v[i+1:]
		if j := strings.IndexByte(pre, '+'); j >= 0 {
			pre = pre[:j]
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return nums, "", false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nums, "", false
		}
		nums[i] = n
	}
	return nums, pre, true
}

func comparePre(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		an, aerr := strconv.Atoi(as[i])
		bn, berr := strconv.Atoi(bs[i])
		switch {
		case aerr == nil && berr == nil:
			if an != bn {
				if an < bn {
					return -1
				}
				return 1
			}
		case aerr == nil:
			return -1
		case berr == nil:
			return 1
		default:
			if c := strings.Compare(as[i], bs[i]); c != 0 {
				return c
			}
		}
	}
	switch {
	case len(as) < len(bs):
		return -1
	case len(as) > len(bs):
		return 1
	}
	return 0
}

// Newer reports whether candidate is a newer release than current.
func Newer(candidate, current string) bool { return Compare(candidate, current) > 0 }
