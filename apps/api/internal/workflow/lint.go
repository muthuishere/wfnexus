package workflow

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const MinRealSteps = 5
const RealStepRule = "requires >= 5 real steps"

// LintResult reports both the ordinary loader validation and the minimum size.
// A broken document still gets a result; Count is zero if it could not decode.
type LintResult struct {
	Path  string
	Count int
	Err   error
}

// LintPaths uses the server's disk parser, expansion and validation. It performs
// no execution or remote resolution. Callers supply locally installed modules
// and an optional catalog just as LoadDir does. Paths are files, workflow
// bundles, or directories of workflows (the same layout LoadDir accepts).
func LintPaths(paths []string, cat Catalog, opts ...LoadOption) []LintResult {
	var results []LintResult
	var groups []*loadGroup
	originals := map[*loadGroup][]*Definition{}
	selections := map[*loadGroup]string{}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			results = append(results, LintResult{Path: path, Err: err})
			continue
		}
		dir, only := path, ""
		if !info.IsDir() {
			dir, only = filepath.Dir(path), filepath.Base(path)
			if only == "workflow.yaml" || only == "workflow.yml" {
				dir, only = filepath.Dir(dir), filepath.Base(dir)
			}
		} else {
			// A directory with workflow.yaml is one bundle, not a source directory.
			_, yamlErr := os.Stat(filepath.Join(path, "workflow.yaml"))
			_, ymlErr := os.Stat(filepath.Join(path, "workflow.yml"))
			if yamlErr == nil || ymlErr == nil {
				dir, only = filepath.Dir(path), filepath.Base(path)
			}
		}
		defs, broken, err := parseDir(dir)
		g := &loadGroup{defs: defs, broken: broken, err: err}
		if err != nil {
			results = append(results, LintResult{Path: path, Err: err})
			continue
		}
		// Reusable tasks belong to the nearest repository root.
		for p := dir; ; p = filepath.Dir(p) {
			if _, e := os.Stat(filepath.Join(p, ".wfx")); e == nil {
				g.tasks, g.err = LoadTasks(filepath.Join(p, RepoTaskDir))
				break
			}
			if _, e := os.Stat(filepath.Join(p, ".git")); e == nil || filepath.Dir(p) == p {
				break
			}
		}
		if g.err != nil {
			results = append(results, LintResult{Path: path, Err: g.err})
			continue
		}
		groups = append(groups, g)
		if only != "" {
			selections[g] = filepath.Join(dir, only)
		}
		originals[g] = append([]*Definition(nil), defs...)
	}
	newExpander(groups, newLoadOptions(opts)).run(cat)
	seen := map[string]bool{}
	for _, g := range groups {
		want := selections[g]
		matches := func(path string) bool { return want == "" || path == want || filepath.Dir(path) == want }
		counts := map[string]int{}
		for _, d := range originals[g] {
			counts[d.Path] = CountRealSteps(d.Steps)
		}
		for _, b := range g.broken {
			if !matches(b.Path) {
				continue
			}
			results = append(results, LintResult{Path: b.Path, Count: counts[b.Path], Err: fmt.Errorf("%s", b.Reason)})
		}
		names := map[string]string{}
		for _, d := range g.defs {
			first, dup := names[d.Name]
			if !dup {
				names[d.Name] = d.Path
			}
			if !matches(d.Path) {
				continue
			}
			n := CountRealSteps(d.Steps)
			var err error
			if n < MinRealSteps {
				err = fmt.Errorf("%s", RealStepRule)
			}
			if dup {
				err = fmt.Errorf("duplicate workflow name %q: first declared in %s", d.Name, first)
			}
			// These are the same authoring checks used by dryrun's Check,
			// beyond the disk loader's structural validation.
			if e := ValidName(d.Name); e != nil {
				err = e
			}
			if e := CheckEnv(d.Name, d.Env); e != nil {
				err = e
			}
			var checkSteps func([]Step)
			checkSteps = func(steps []Step) {
				for _, st := range steps {
					if e := CheckEnv(d.Name+"/"+st.ID, st.Env); e != nil {
						err = e
					}
					checkSteps(st.Steps)
				}
			}
			checkSteps(d.Steps)
			results = append(results, LintResult{Path: d.Path, Count: n, Err: err})
		}
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Path < results[j].Path })
	out := results[:0]
	for _, r := range results {
		if !seen[r.Path] {
			seen[r.Path] = true
			out = append(out, r)
		}
	}
	return out
}

// Only the source-relative archive entry is reserved. An ancestor of the
// source directory may be named archive without disabling the checkout.
func archivedPath(path string) bool {
	return filepath.Base(filepath.Clean(path)) == "archive"
}

var promptTemplates = regexp.MustCompile(`(?s){{.*?}}`)

func substantivePrompt(prompt string) bool {
	prompt = promptTemplates.ReplaceAllString(prompt, " ")
	chars := 0
	for _, r := range prompt {
		if !unicode.IsSpace(r) {
			chars++
		}
	}
	return len(strings.Fields(prompt)) >= 8 && chars >= 40
}

// CountRealSteps counts distinct statically defined actions after expansion.
// IDs, labels and dependency wiring do not make repeated actions distinct.
// Prompts require eight words and forty non-whitespace characters outside
// templates; soul references, approvals, decisions, sends and starts count.
// Loop bodies count once, regardless of the number of iterations.
func CountRealSteps(steps []Step) int {
	seen := map[string]bool{}
	var count func([]Step) int
	count = func(steps []Step) int {
		n := 0
		for _, s := range steps {
			if s.RequiresApproval || substantivePrompt(s.Prompt) || strings.TrimSpace(s.Soul) != "" || s.Judge != nil || s.Send != nil || s.Start != nil || realScript(s.Run) {
				action := s
				action.Run = normalizeShellAction(action.Run)
				action.ID, action.Name, action.Description = "", "", ""
				action.Needs, action.Steps = nil, nil
				action.JobID, action.CallHead, action.CallSelf = "", "", ""
				key, _ := json.Marshal(action)
				if !seen[string(key)] {
					seen[string(key)] = true
					n++
				}
			}
			n += count(s.Steps)
		}
		return n
	}
	return count(steps)
}

// normalizeShellAction ignores formatting and comments outside quoted or escaped
// text, retaining newlines because they separate shell commands.
func normalizeShellAction(script string) string {
	var out strings.Builder
	quote := rune(0)
	escaped, comment, space, boundary := false, false, false, true
	newlines := 0
	for _, r := range script {
		if comment {
			if r != '\n' {
				continue
			}
			comment = false
		}
		if escaped {
			out.WriteRune(r)
			escaped = false
			boundary = false
			continue
		}
		if quote == 0 && (r == ' ' || r == '\t') {
			space, boundary = true, true
			continue
		}
		if quote == 0 && r == '#' && boundary {
			comment = true
			continue
		}
		if quote == 0 && r == '\n' {
			space = false
			if out.Len() > 0 {
				newlines++
			}
			boundary = true
			continue
		}
		if newlines > 0 {
			out.WriteString(strings.Repeat("\n", newlines))
			newlines = 0
		} else if space && out.Len() > 0 {
			out.WriteByte(' ')
		}
		space = false
		out.WriteRune(r)
		if r == '\\' && quote != '\'' {
			escaped = true
		} else if quote != 0 {
			if r == quote {
				quote = 0
			}
		} else if r == '\'' || r == '"' {
			quote = r
		}
		boundary = quote == 0 && strings.ContainsRune(";&|()", r)
	}
	return out.String()
}

// Discarded output and descriptor duplication do not create work by themselves.
// Require a complete literal target, so /dev/null.log remains a file write.
var discardRedirect = regexp.MustCompile(`^>[ \t]*(/dev/null|"/dev/null"|'/dev/null'|&[0-9]+)($|[ \t\r\n;&|<>])`)

// realScript recognizes commands separated by unquoted shell control tokens.
// Quoted text and comments cannot manufacture an action. Output redirections
// to files are work; substitutions and shell -c bodies are analysed.
// Unknown commands/shell syntax are treated as work; scripts are never run.
func realScript(script string) bool {
	var word strings.Builder
	var command []string
	quote := rune(0)
	escaped, comment := false, false
	real := false
	flushWord := func() {
		if word.Len() > 0 {
			command = append(command, word.String())
			word.Reset()
		}
	}
	flush := func() {
		flushWord()
		if len(command) > 0 {
			// Explicit project executables are evidence even when their basename
			// happens to match a padding command (for example ./test).
			if strings.HasPrefix(command[0], "./") || strings.HasPrefix(command[0], "../") {
				real = true
				command = nil
				return
			}
			name := strings.ToLower(filepath.Base(command[0]))
			switch name {
			case "sh", "bash":
				for i, arg := range command[1:] {
					if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "c") && i+2 < len(command) {
						real = real || realScript(command[i+2])
						command = nil
						return
					}
				}
				// A shell executing a script file is work.
				for _, arg := range command[1:] {
					if !strings.HasPrefix(arg, "-") {
						real = true
						break
					}
				}
			case "ls", "cat", "pwd", "date", "env", "printenv", "whoami", "hostname", "touch", "wc", "test", "[", "head", "tail", "true", "false", "echo", "printf", "sleep", ":", "exit", "set", "export", "cd", "rem", "uname", "id", "which", "type":
			default:
				real = true
			}
		}
		command = nil
	}
	runes := []rune(script)
	skipUntil := -1
	for i, r := range runes {
		if i <= skipUntil {
			continue
		}
		substitution := r == '`' || (r == '$' && i+1 < len(runes) && runes[i+1] == '(')
		if comment {
			if r == '\n' {
				comment = false
				flush()
			}
			continue
		}
		if escaped {
			word.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != '\'' && substitution {
			if body, end, ok := shellSubstitution(runes, i); ok {
				real = real || realScript(body)
				skipUntil = end
				continue
			}
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
			continue
		}
		switch {
		case r == '\'' || r == '"':
			quote = r
		case r == '#' && word.Len() == 0:
			comment = true
		case r == '>':
			start := i
			if i+1 < len(runes) && runes[i+1] == '>' {
				start++
			}
			if match := discardRedirect.FindStringSubmatchIndex(string(runes[start:])); match != nil {
				// A numeric word immediately before > is a file descriptor.
				if digits := word.String(); digits != "" && strings.Trim(digits, "0123456789") == "" {
					word.Reset()
				}
				flushWord()
				skipUntil = start + len([]rune(string(runes[start:])[:match[3]])) - 1
				continue
			}
			real = true
			word.WriteRune(r)
		case r == ';' || r == '&' || r == '|' || r == '\n' || r == '\r':
			flush()
		case unicode.IsSpace(r):
			flushWord()
		default:
			word.WriteRune(r)
		}
	}
	flush()
	return real
}

// shellSubstitution extracts a command body without executing it. Parentheses
// inside quoted strings do not close a $(...) substitution.
func shellSubstitution(runes []rune, start int) (string, int, bool) {
	backtick := runes[start] == '`'
	body := start + 2
	if backtick {
		body = start + 1
	}
	depth, quote, escaped := 1, rune(0), false
	for i := body; i < len(runes); i++ {
		r := runes[i]
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if backtick && r == '`' {
			return string(runes[body:i]), i, true
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			}
			continue
		}
		if r == '\'' || r == '"' {
			quote = r
			continue
		}
		if !backtick {
			if r == '(' {
				depth++
			}
			if r == ')' {
				depth--
				if depth == 0 {
					return string(runes[body:i]), i, true
				}
			}
		}
	}
	return "", 0, false
}
