// Package update implements osd self-update from GitHub release assets
// and the cached outdated-version check that warns when a newer release
// exists.
package update

import (
	"cmp"
	"strconv"
	"strings"
)

// Version is a parsed semantic version. Build metadata is ignored for
// ordering, matching how release tags compare.
type Version struct {
	Major, Minor, Patch int
	// PreRelease is the dot-separated pre-release part without the leading
	// hyphen; it is empty for a final release.
	PreRelease string
}

// ParseVersion parses vX.Y.Z or X.Y.Z with an optional pre-release and build
// metadata. The second return value is false for anything that is not a
// semantic version, such as "dev", a bare commit hash, or malformed input
// like "v1.2.3-", "v1.2.3+", or "v1.2.3-rc..1".
func ParseVersion(s string) (Version, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		metadata := s[i+1:]
		s = s[:i] // build metadata never affects ordering
		if !validIdentifiers(metadata) {
			return Version{}, false
		}
	}
	var preRelease string
	if i := strings.IndexByte(s, '-'); i >= 0 {
		s, preRelease = s[:i], s[i+1:]
		if preRelease == "" || !validIdentifiers(preRelease) {
			return Version{}, false
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return Version{}, false
	}
	var version Version
	for i, part := range parts {
		if !isDecimal(part) {
			return Version{}, false
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return Version{}, false
		}
		switch i {
		case 0:
			version.Major = n
		case 1:
			version.Minor = n
		case 2:
			version.Patch = n
		}
	}
	version.PreRelease = preRelease
	return version, true
}

// Compare orders two versions following semver: numeric fields first, then
// pre-release precedence, where a final release outranks any pre-release of
// the same numeric triple.
func (v Version) Compare(other Version) int {
	if c := cmp.Compare(v.Major, other.Major); c != 0 {
		return c
	}
	if c := cmp.Compare(v.Minor, other.Minor); c != 0 {
		return c
	}
	if c := cmp.Compare(v.Patch, other.Patch); c != 0 {
		return c
	}
	return comparePreRelease(v.PreRelease, other.PreRelease)
}

func comparePreRelease(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == "":
		return 1 // a final release outranks any pre-release
	case b == "":
		return -1
	}
	idsA, idsB := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(idsA) && i < len(idsB); i++ {
		if c := comparePreReleaseID(idsA[i], idsB[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(idsA), len(idsB))
}

// comparePreReleaseID follows semver 11.4: numeric identifiers compare
// numerically and sort below alphanumeric identifiers, which compare
// lexically.
func comparePreReleaseID(a, b string) int {
	aNumber, aNumeric := parseNumericID(a)
	bNumber, bNumeric := parseNumericID(b)
	switch {
	case aNumeric && bNumeric:
		return cmp.Compare(aNumber, bNumber)
	case aNumeric:
		return -1
	case bNumeric:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

func parseNumericID(s string) (int, bool) {
	if !isDecimal(s) {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return n, true
}

// ReleaseBuild marks binaries produced by the release pipeline. It is set
// to "true" via -ldflags by hack/release-build.sh and stays empty for make
// build and plain go build output, so no locally built binary can pose as a
// published release: building a clean tag with make build yields the same
// version string as the release, and only the stamp tells them apart.
var ReleaseBuild string

// IsReleaseBuild reports whether the running binary is a published release:
// stamped by the release pipeline (ReleaseBuild) and carrying a clean tagged
// version such as v1.2.3 or v1.2.3-rc.1. Everything else is a development
// build: local builds lack the stamp, and carry "dev", a bare commit hash,
// or a git-describe suffix such as "v1.2.3-14-gabc1234" (with "-dirty"
// appended for uncommitted changes).
func IsReleaseBuild(version string) bool {
	if ReleaseBuild != "true" {
		return false
	}
	trimmed := strings.TrimSpace(version)
	if !strings.HasPrefix(trimmed, "v") {
		return false
	}
	parsed, ok := ParseVersion(trimmed)
	if !ok {
		return false
	}
	return !hasDescribeMarker(parsed.PreRelease)
}

// hasDescribeMarker detects git-describe pre-release parts: a "dirty" token
// or a commit-hash identifier, a "g" followed by at least seven lowercase
// hexadecimal characters. Both can appear inside a hyphen-delimited
// identifier (git describe appends them, for example "rc.1-dirty").
func hasDescribeMarker(preRelease string) bool {
	for _, identifier := range strings.Split(preRelease, ".") {
		for _, part := range strings.Split(identifier, "-") {
			if part == "dirty" {
				return true
			}
			if len(part) >= 8 && strings.HasPrefix(part, "g") && isLowerHex(part[1:]) {
				return true
			}
		}
	}
	return false
}

// validIdentifiers reports whether a dot-separated pre-release or build
// metadata part is well formed: nonempty identifiers of ASCII alphanumerics
// and hyphens (semver 9-10).
func validIdentifiers(part string) bool {
	if part == "" {
		return false
	}
	for _, identifier := range strings.Split(part, ".") {
		if identifier == "" {
			return false
		}
		for _, r := range identifier {
			switch {
			case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '-':
			default:
				return false
			}
		}
	}
	return true
}

func isDecimal(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isLowerHex(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}
