package nix

import (
	"cmp"
	"strings"
)

// Version comparison ported from dix (src/diff/version.rs): versions split
// into components on separators; components compare digit runs by value and
// text runs case-insensitively. After a shared prefix, pre-release suffixes
// (-rc1) sort below the base and other suffixes (-unstable-2026-01-25) above it.

const versionSeparators = ".-_+*=× "

var preReleaseMarkers = []string{"alpha", "beta", "pre", "rc"}

// VersionPiece is a component or a separator of a version string.
type VersionPiece struct {
	Text string
	Sep  bool
}

// VersionPieces splits v into alternating components and single separators.
func VersionPieces(v string) []VersionPiece {
	var out []VersionPiece
	for v != "" {
		r := []rune(v)[0]
		if strings.ContainsRune(versionSeparators, r) {
			n := len(string(r))
			out = append(out, VersionPiece{Text: v[:n], Sep: true})
			v = v[n:]
			continue
		}
		end := strings.IndexFunc(v, func(r rune) bool { return strings.ContainsRune(versionSeparators, r) })
		if end < 0 {
			end = len(v)
		}
		out = append(out, VersionPiece{Text: v[:end]})
		v = v[end:]
	}
	return out
}

func versionComponents(v string) []string {
	var out []string
	for _, p := range VersionPieces(v) {
		if !p.Sep {
			out = append(out, p.Text)
		}
	}
	return out
}

type componentRank int

const (
	rankPreRelease componentRank = iota
	rankMissing
	rankFirstNumeric
	rankFirstText
	rankSuffixText
	rankSuffixNumeric
)

func isNumeric(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func rankOf(index int, comp string, present bool) componentRank {
	switch {
	case !present:
		return rankMissing
	case index == 0 && isNumeric(comp):
		return rankFirstNumeric
	case index == 0:
		return rankFirstText
	case isNumeric(comp):
		return rankSuffixNumeric
	}
	lower := strings.ToLower(comp)
	for _, m := range preReleaseMarkers {
		if strings.HasPrefix(lower, m) {
			return rankPreRelease
		}
	}
	return rankSuffixText
}

// segments splits "rc10" into "rc", "10".
func segments(s string) []string {
	var out []string
	for i := 0; i < len(s); {
		digit := isDigit(s[i])
		j := i + 1
		for j < len(s) && isDigit(s[j]) == digit {
			j++
		}
		out = append(out, s[i:j])
		i = j
	}
	return out
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }

func compareSegment(a, b string) int {
	ad, bd := isDigit(a[0]), isDigit(b[0])
	switch {
	case ad && bd:
		a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
		return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
	case ad:
		return -1
	case bd:
		return 1
	}
	return strings.Compare(strings.ToLower(a), strings.ToLower(b))
}

func compareComponent(a, b string) int {
	as, bs := segments(a), segments(b)
	for i := range min(len(as), len(bs)) {
		if c := compareSegment(as[i], bs[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(as), len(bs))
}

func isHexHash(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isDigit(c) && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func hasHexLetter(s string) bool { return strings.ContainsAny(s, "abcdef") }

// versionOrdering reports how a compares to b, or ok=false when the change is
// unordered (e.g. one git hash to another).
func versionOrdering(a, b string) (ord int, ok bool) {
	ac, bc := versionComponents(a), versionComponents(b)
	unordered := false
	for i := range max(len(ac), len(bc)) {
		var x, y string
		xok, yok := i < len(ac), i < len(bc)
		if xok {
			x = ac[i]
		}
		if yok {
			y = bc[i]
		}
		if xok == yok && x == y {
			continue
		}
		rank := cmp.Compare(rankOf(i, x, xok), rankOf(i, y, yok))
		if !xok || !yok {
			if rank != 0 {
				return rank, true
			}
			continue
		}
		if isHexHash(x) && isHexHash(y) && (hasHexLetter(x) || hasHexLetter(y)) {
			unordered = true
			continue
		}
		if c := compareComponent(x, y); c != 0 {
			return cmp.Or(rank, c), true
		}
	}
	return 0, !unordered
}

// CompareVersions is a total order for sorting: semantic order first, then raw string.
func CompareVersions(a, b string) int {
	ord, ok := versionOrdering(a, b)
	if !ok {
		ord = 0
	}
	return cmp.Or(ord, strings.Compare(a, b))
}
