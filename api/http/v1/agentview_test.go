package v1

import (
	"slices"
	"testing"
)

// TestDiffNamesTheApprovalChoice: a tool that changed only in whether it
// asks a person, or may be allowed for good, is among the changed ones.
func TestDiffNamesTheApprovalChoice(t *testing.T) {
	of := func(id string, tool registeredTool) loaded {
		tool.Name = "pay"
		l := loaded{ok: true, tools: []registeredTool{tool}}
		l.v.ID, l.v.ManifestHash = id, id
		return l
	}
	d := diffManifests(of("a", registeredTool{NoApproval: true}), of("b", registeredTool{RequireApproval: true, AllowAlways: true}))
	if len(d.ToolsChanged) != 1 || !slices.Equal(d.ToolsChanged[0].Fields, []string{"allow_always", "needs_approval", "no_approval"}) {
		t.Errorf("changed = %+v", d.ToolsChanged)
	}
}
