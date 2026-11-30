package pi

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The client fills in its configuration by replacing ConfigLine, so the
// extension must carry it exactly once.
func TestExtensionCarriesTheConfigLineOnce(t *testing.T) {
	if n := strings.Count(Extension, ConfigLine); n != 1 {
		t.Fatalf("extension has %d copies of %q, want 1", n, ConfigLine)
	}
}

// Pi shows a package changelog only when package.json's version rises, so it
// must follow VERSION, and the manifest must load this extension.
func TestPackageManifestFollowsVersion(t *testing.T) {
	data, err := os.ReadFile("../../package.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Version string `json:"version"`
		Pi      struct {
			Extensions    []string `json:"extensions"`
			ChangelogPath string   `json:"changelogPath"`
		} `json:"pi"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	version, err := os.ReadFile("../../VERSION")
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Version != strings.TrimSpace(string(version)) {
		t.Fatalf("package.json version %q does not match VERSION %q", manifest.Version, strings.TrimSpace(string(version)))
	}
	if len(manifest.Pi.Extensions) != 1 || manifest.Pi.Extensions[0] != "./integrations/pi/extension.ts" {
		t.Fatalf("package.json must load integrations/pi/extension.ts, got %v", manifest.Pi.Extensions)
	}
	changelog, err := os.ReadFile("../../" + manifest.Pi.ChangelogPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(changelog), "## ["+manifest.Version+"]") {
		t.Fatalf("%s has no entry for %s", manifest.Pi.ChangelogPath, manifest.Version)
	}
}

// extension.test.mjs drives the real extension with a fake Pi API. It needs a
// Node that runs TypeScript directly. Locally an older Node skips and says so;
// in CI, which installs Node 24, that is a failure, never a silent skip.
func TestExtensionBehavior(t *testing.T) {
	unavailable := t.Skip
	if os.Getenv("CI") != "" {
		unavailable = t.Fatal
	}
	node, err := exec.LookPath("node")
	if err != nil {
		unavailable("node is not installed")
		return
	}
	if exec.Command(node, "-e", "process.exit(process.features.typescript ? 0 : 1)").Run() != nil {
		unavailable("this Node cannot run TypeScript directly; use Node 23.6 or later")
		return
	}
	if out, err := exec.Command(node, "--test", "extension.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("extension.test.mjs failed: %v\n%s", err, out)
	}
}
