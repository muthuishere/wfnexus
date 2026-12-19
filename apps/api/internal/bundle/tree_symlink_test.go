package bundle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A symlink inside a checked-out bundle must not make the server read a file
// outside the tree (the manifest, or any carried file).
func TestFromTreeRefusesASymlinkThatLeavesTheTree(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, link := range map[string]string{ManifestPath: ManifestPath, "a file": "workflow.yaml"} {
		dir := t.TempDir()
		if name != ManifestPath {
			_ = os.WriteFile(filepath.Join(dir, ManifestPath), []byte("{}"), 0o644)
		}
		if err := os.Symlink(outside, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
		_, err := FromTree(dir)
		if err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Errorf("%s: want a symlink refusal, got %v", name, err)
		}
	}
}
