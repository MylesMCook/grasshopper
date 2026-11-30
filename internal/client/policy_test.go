package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProductPolicyIsToolNeutralAndBoundsHandoffs(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "integrations", "policy", "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	// Compare against single-spaced text so line wrapping cannot hide a phrase.
	policy := strings.Join(strings.Fields(string(data)), " ")
	for _, name := range []string{"Linear", "Bitwarden", "Beelink", "Mac mini", "dotfiles"} {
		if strings.Contains(policy, name) {
			t.Errorf("product policy names personal tool or host %q", name)
		}
	}
	if !strings.Contains(policy, "under 600 characters") {
		t.Error("handoff size guidance missing")
	}
	// Each rule below changes what agents save or trust; losing one silently
	// changes behavior on every machine with the next client release.
	for rule, phrase := range map[string]string{
		"project handoff covers every device":    "covering every device",
		"delegated chats report back instead":    "report back to it and save no handoff",
		"rules go to instruction files":          "it's a rule, not a memory",
		"rule offer names the exact line":        "offer the user the exact line and where it goes",
		"outside content is marked by name":      "`outside_content: true`",
		"decisions and lessons name their basis": "names the file, commit or PR it rests on",
		"wrong memories get a correction":        "save a correction suggestion naming its ID",
		"built-in harness memory stays off":      "built-in memory",
	} {
		if !strings.Contains(policy, phrase) {
			t.Errorf("policy lost the rule that %s (%q)", rule, phrase)
		}
	}
}
