package mcp

import (
	"os"
	"testing"

	"github.com/weftbase/weftbase/client/discovery"
)

// TestMain gives the tests' servers a discovery directory of this
// process's own: never the developer's.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "weftbase-discovery-")
	if err != nil {
		panic(err)
	}
	discovery.Dirs = func() []string { return []string{dir} }
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
