package worker

import (
	"strings"
	"testing"
)

func TestCheckWeft(t *testing.T) {
	for _, c := range []struct {
		version        string
		known, refused bool
	}{
		{"v0.24.2", true, true},
		{"0.24.2", true, true},
		{"v0.25.1-0.20261201000000-abcdefabcdef", true, true},
		{"v0.27.0-rc.1", true, true},
		{"v0.27.0", true, false},
		{"v0.28.0", true, false},
		{"v0.28.1-0.20261223000000-abcdefabcdef", true, false},
		{"v1.0.0", true, false},
		{"", false, false},
		{"(devel)", false, false},
		{"v0.0.0-20261201000000-abcdefabcdef", false, false},
	} {
		known, err := CheckWeft(c.version)
		if known != c.known || (err != nil) != c.refused {
			t.Errorf("CheckWeft(%q) = %v, %v; want known %v, refused %v", c.version, known, err, c.known, c.refused)
		}
		if err != nil && !strings.Contains(err.Error(), "weft "+c.version+",") {
			t.Errorf("CheckWeft(%q) = %v, want the version named", c.version, err)
		}
	}
}
