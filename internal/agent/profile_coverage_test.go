package agent

import (
	"testing"

	"github.com/gigovich/aigem/internal/tools"
)

// TestEveryCapabilityProfileAllowsSkillTool guards against a repeat of
// the read_chat/read_threads incident: a tool renamed in this package silently
// falling out of every capability profile's allowlist in internal/tools, with
// no compile error and no other test failure to show for it. -p does not depend
// on that entry as the code stands - cmd/aigem/main.go registers the skill tool
// after it applies Subset(profile.Allow), and Subset copies a name only if the
// registry already holds it - so this is forward protection against a change in
// registration order. It compares against the constant, not the string literal,
// so a rename of the constant fails this test too.
func TestEveryCapabilityProfileAllowsSkillTool(t *testing.T) {
	for _, p := range tools.CapabilityProfiles {
		if !p.Allows(SkillToolName) {
			t.Errorf("capability profile %q does not allow %q", p.Name, SkillToolName)
		}
	}
}
