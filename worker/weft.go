package worker

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// OldestWeft is the oldest weft release a build may be made with. A
// build on an earlier one records its runs in a form this server does
// not read.
const OldestWeft = "v0.27.0"

// CheckWeft refuses the weft version a build registered with
// (wire.Build.WeftVersion) when it is older than OldestWeft: the error
// is the sentence for whoever runs the build. known is false when the
// version does not say which release it is (none given, "(devel)", or a
// commit that follows no tag, "v0.0.0-…"): a build from a source
// checkout. Such a build is let in, and the caller logs that its version
// was not checked.
func CheckWeft(version string) (known bool, err error) {
	v, pre, ok := parseVersion(version)
	if !ok || v == [3]int{} {
		return false, nil
	}
	oldest, _, _ := parseVersion(OldestWeft)
	if c := slices.Compare(v[:], oldest[:]); c < 0 || c == 0 && pre {
		return true, fmt.Errorf("this build was made with weft %s, and this server reads only what weft %s and later records: "+
			"rebuild it with the current github.com/weftbase/weftbase/client, deploy it and promote the new version", version, OldestWeft)
	}
	return true, nil
}

// parseVersion reads "v1.2.3" (the v may be missing); pre reports a
// pre-release or a commit before that release ("v1.2.3-…").
func parseVersion(s string) (v [3]int, pre, ok bool) {
	s, _, _ = strings.Cut(strings.TrimPrefix(s, "v"), "+")
	s, _, pre = strings.Cut(s, "-")
	parts := strings.Split(s, ".")
	if len(parts) != len(v) {
		return v, false, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return v, false, false
		}
		v[i] = n
	}
	return v, pre, true
}
