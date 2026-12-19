package remoteuse

import (
	"errors"
	"strings"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/bundle"
)

func skillBundle(skill string) *bundle.Bundle {
	return &bundle.Bundle{Files: map[string][]byte{
		bundle.WorkflowPath:             []byte("name: carried\nsteps:\n  - id: a\n    run: \"true\"\n"),
		"skills/" + skill + "/SKILL.md": []byte("---\nname: " + skill + "\ndescription: carried skill\n---\nbody\n"),
	}}
}

// A fetched bundle's skills pass the skill guard BEFORE they become a root: a
// refusal fails the `use:`, and the root is not adopted.
func TestInstallRefusesABundleWhoseSkillsTheGuardRefuses(t *testing.T) {
	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	r := New(nil, t.TempDir())
	var gotNames []string
	r.SetSkillGuard(func(root string, names []string) error {
		gotNames = names
		return errors.New("a skill this bundle carries is already provided")
	})
	if _, err := r.install(skillBundle("shared-name"), digest); err == nil || !strings.Contains(err.Error(), "already provided") {
		t.Fatalf("want the guard's refusal, got %v", err)
	}
	if len(gotNames) != 1 || gotNames[0] != "shared-name" {
		t.Errorf("the guard saw %v", gotNames)
	}
	if len(r.Roots()) != 0 {
		t.Errorf("a refused bundle's root was adopted: %v", r.Roots())
	}
	// twin: with no guard (or one that accepts) the same bundle installs
	r.SetSkillGuard(func(string, []string) error { return nil })
	if _, err := r.install(skillBundle("shared-name"), digest); err != nil {
		t.Fatal(err)
	}
	if len(r.Roots()) != 1 {
		t.Errorf("roots = %v", r.Roots())
	}
}
