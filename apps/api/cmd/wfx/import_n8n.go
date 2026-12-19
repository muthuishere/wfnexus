package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/muthuishere/wfnexus/apps/api/internal/n8nimport"
	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

const importN8NUsage = "usage: wfx import n8n <file.json|-> [--name <workflow-name>] [--out <file.yaml>|-] [--force] [--apply [--project p]] [--json]"

// The converter and the install are variables so the tests can stand in for
// them: the conversion is local and the install is exactly `wfx apply`.
var (
	convertN8N      = n8nimport.Convert
	applyN8NInstall = func(args []string) error { return apply(args, true) }
)

// importCmd is `wfx import`: `wfx import n8n <file>` converts an n8n export,
// anything else is a repository to import as a project, as it always was.
func importCmd(args []string) error {
	if len(args) > 0 && args[0] == "n8n" {
		return importN8N(args[1:])
	}
	return importRepo(args)
}

func importN8N(args []string) error { return importN8NTo(args, os.Stdin, os.Stdout, os.Stderr) }

// importN8NTo converts one n8n workflow export into a WFNexus workflow file.
// The conversion runs on this machine: only --apply talks to the server.
func importN8NTo(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	var src, name, out, project string
	var outSet, force, install, asJSON bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		value := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("%s needs a value\n%s", a, importN8NUsage)
			}
			i++
			return args[i], nil
		}
		var err error
		switch {
		case a == "--name":
			name, err = value()
		case a == "--out", a == "-o":
			out, err = value()
			outSet = true
		case a == "--project":
			project, err = value()
		case a == "--force":
			force = true
		case a == "--apply":
			install = true
		case a == "--json":
			asJSON = true
		case strings.HasPrefix(a, "-") && a != "-":
			err = fmt.Errorf("unknown flag %s\n%s", a, importN8NUsage)
		case src != "":
			err = fmt.Errorf("one n8n export at a time: got %s and %s\n%s", src, a, importN8NUsage)
		default:
			src = a
		}
		if err != nil {
			return err
		}
	}
	switch {
	case src == "":
		return fmt.Errorf("%s", importN8NUsage)
	case outSet && out == "":
		return fmt.Errorf("--out needs a path, or - for stdout\n%s", importN8NUsage)
	case asJSON && out == "-":
		return fmt.Errorf("--json and --out - both write to stdout: pick one")
	case asJSON && install:
		return fmt.Errorf("--json cannot be combined with --apply: apply reports in text")
	case project != "" && !install:
		return fmt.Errorf("--project only applies with --apply")
	}

	var data []byte
	var err error
	if src == "-" {
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(src)
	}
	if err != nil {
		return fmt.Errorf("reading the n8n export: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return fmt.Errorf("%s is empty: expected an n8n workflow export (JSON)", map[bool]string{true: "stdin", false: src}[src == "-"])
	}
	res, err := convertN8N(data, n8nimport.Options{Name: name})
	if err != nil {
		return fmt.Errorf("converting %s: %w", src, err)
	}
	if res == nil || res.Name == "" || len(res.YAML) == 0 {
		return fmt.Errorf("converting %s: the converter returned no workflow", src)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}
	counts := fmt.Sprintf("(%d nodes -> %d steps)", res.Nodes, res.Steps)

	// Where the file goes. --json and --apply write no file unless --out names one.
	path := out
	if !outSet && !asJSON && !install {
		path = res.Name + ".yaml"
	}
	switch {
	case path == "-":
		if _, err := stdout.Write(res.YAML); err != nil {
			return err
		}
	case path != "":
		if err := writeNewFile(path, res.YAML, force); err != nil {
			return err
		}
		if !asJSON {
			fmt.Fprintf(stdout, "wrote %s %s\n", path, counts)
		}
	}

	if asJSON {
		warnings := res.Warnings
		if warnings == nil {
			warnings = []string{}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"name": res.Name, "yaml": string(res.YAML), "warnings": warnings, "nodes": res.Nodes, "steps": res.Steps,
		})
	}
	if !install {
		return nil
	}
	return applyConverted(res, project)
}

// writeNewFile writes path, refusing to replace a file that is already there
// unless force is set.
func writeNewFile(path string, data []byte, force bool) error {
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o644)
	if os.IsExist(err) {
		return fmt.Errorf("%s already exists: pass --force to overwrite it, or --out <path> to write elsewhere", path)
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// applyConverted installs the converted workflow through `wfx apply`'s own
// path. The shape is checked here first with the loader's code, as
// `wfx validate` does, so a conversion the server would refuse is named before
// anything is sent.
func applyConverted(res *n8nimport.Result, project string) error {
	dir, err := os.MkdirTemp("", "wfx-import-n8n-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, res.Name+".yaml")
	if err := os.WriteFile(path, res.YAML, 0o600); err != nil {
		return err
	}
	local, err := workflow.DecodeYAMLStrict(res.YAML)
	if err != nil {
		return fmt.Errorf("the converted workflow %s is not valid: %w", res.Name, err)
	}
	if err := workflow.Check(local, localCatalog(path)); err != nil {
		return fmt.Errorf("the converted workflow %s is not valid: %w", res.Name, err)
	}
	args := []string{path}
	if project != "" {
		args = append(args, "--project", project)
	}
	return applyN8NInstall(args)
}
