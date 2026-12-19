package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/muthuishere/wfnexus/apps/api/internal/catalog"
	"github.com/muthuishere/wfnexus/apps/api/internal/skills"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

func lintCmd(paths []string) error { return lintTo(paths, os.Stdout) }

func lintTo(paths []string, out io.Writer) error {
	root := lintRoot()
	if len(paths) == 0 {
		paths = []string{filepath.Join(root, "wfnexus/workflows"), filepath.Join(root, "wfnexus/templates"), filepath.Join(root, "config/workflows")}
		// An absent optional config directory is an empty workflow set.
		if _, err := os.Stat(paths[2]); os.IsNotExist(err) {
			paths = paths[:2]
		}
	}
	modules, _ := workflow.FindModules("local", filepath.Join(root, "wfnexus/modules"))
	cat, err := catalog.Load(filepath.Join(root, "wfnexus/registries.json"), "")
	if err != nil {
		return err
	}
	validator := catalog.NewValidator(skills.Load(filepath.Join(root, "wfnexus/skills")), cat)
	failed := false
	for _, r := range workflow.LintPaths(paths, validator, workflow.WithModules(modules)) {
		status := "OK"
		detail := ""
		if r.Err != nil {
			status = "FAIL"
			failed = true
			if r.Err.Error() != workflow.RealStepRule {
				detail = "; " + strings.Join(strings.Fields(r.Err.Error()), " ")
			}
		}
		fmt.Fprintf(out, "%s %s: %d real steps; %s%s\n", status, r.Path, r.Count, workflow.RealStepRule, detail)
	}
	if failed {
		return fmt.Errorf("workflow lint failed")
	}
	return nil
}

// Resolve defaults from any directory in the hosted checkout or its nested
// source tree, without consulting server config, credentials or the network.
func lintRoot() string {
	cwd, _ := os.Getwd()
	for p := cwd; ; p = filepath.Dir(p) {
		if st, err := os.Stat(filepath.Join(p, "wfnexus/workflows")); err == nil && st.IsDir() {
			return p
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	return cwd
}
