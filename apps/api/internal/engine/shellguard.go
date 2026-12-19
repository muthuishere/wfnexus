package engine

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// A shell-aware matcher for guardrail rules on the bash tool. BEST-EFFORT.
//
// A plain substring test is both too loose ("gh " matches "through ") and too
// easy to step around ("git -c x=y push", "git -C . push", "g=git; $g push",
// tabs). For bash, a rule's args_contain needles are therefore also tested
// against the parsed command line: the text is split into simple commands with
// shell-word rules (quotes incl. $'..', escapes, ; & | newline, $( ), backticks,
// subshells, heredocs, sh -c strings), env assignments, redirections and
// wrapper commands (env, sudo, nohup, xargs ...) are peeled off, the command
// name is resolved to its base name, and git's global options are skipped
// before the subcommand is compared. A command whose NAME is only known at run
// time ($g, $(x), eval) cannot be judged, so a guarded step refuses it; so does
// text it cannot parse (an unterminated quote).
//
// This is NOT a sandbox. Pipes into a shell, scripts written then run, git
// aliases set by "git config", find -exec, awk system(), env -S and other
// shells all get past it; the enforcement that holds is OS-level.

type shellCmd struct {
	argv    []string // argv[0] is the command's base name, lower-cased
	dynamic bool     // the command name is computed at run time (or the text did not parse)
	redirs  []string // redirection words (">/dev/tcp/x/80")
	code    []string // code an interpreter runs: -c/-e strings, -r/-M modules, heredoc and here-string bodies
}

var (
	assignWord   = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*=")
	redirectWord = regexp.MustCompile("^[0-9]*[<>]+&?$")
	redirectAtt  = regexp.MustCompile("^[0-9]*[<>]")
	plainVar     = regexp.MustCompile("^\\$\\{?[A-Za-z_][A-Za-z0-9_]*\\}?$")
	needleWord   = regexp.MustCompile("^[a-z0-9_./:=,@+-]+$")
	reserved     = map[string]bool{"{": true, "}": true, "!": true, "then": true, "else": true, "elif": true, "do": true, "if": true, "while": true, "until": true, "fi": true, "done": true}
	shells       = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true}
)

type shWord struct {
	text    string
	dynamic bool
}

type heredoc struct {
	delim  string
	quoted bool
	strip  bool
}

// parseShell returns every simple command in script, recursing into command
// substitutions, backticks, subshells, heredocs and sh -c strings.
func parseShell(script string, depth int) []shellCmd {
	bad := []shellCmd{{argv: []string{"<unparsable>"}, dynamic: true}}
	if depth > 5 {
		return bad
	}
	var (
		cmds      []shellCmd
		line      []shWord
		cur       strings.Builder
		have      bool
		dynamic   bool
		broken    bool
		pending   []heredoc
		piped     string
		lineStart int
	)
	rs := []rune(script)
	endWord := func() {
		if have {
			line = append(line, shWord{cur.String(), dynamic})
		}
		cur.Reset()
		have, dynamic = false, false
	}
	endCmd := func(pipe bool) {
		endWord()
		if len(line) == 0 {
			return
		}
		res := resolveShell(line, depth)
		for k := range res {
			if piped != "" && readsStdin(res[k]) {
				res = append(res, feed(&res[k], []string{piped}, depth)...)
			}
		}
		cmds = append(cmds, res...)
		piped = ""
		if pipe && len(res) > 0 {
			piped = pipedText(res[0])
		}
		line = nil
	}
	matching := func(i int, open, closeR rune) int { // index of the balanced closer, or len
		d := 0
		for ; i < len(rs); i++ {
			switch rs[i] {
			case '\\':
				i++
			case open:
				d++
			case closeR:
				d--
				if d == 0 {
					return i
				}
			}
		}
		broken = true
		return len(rs)
	}
	sub := func(from, to int) {
		cmds = append(cmds, parseShell(string(rs[from:min(max(to, from), len(rs))]), depth+1)...)
	}
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		next := func(k int) rune {
			if i+k < len(rs) {
				return rs[i+k]
			}
			return 0
		}
		switch {
		case c == ' ' || c == '\t' || c == '\r':
			endWord()
		case c == '\n':
			endCmd(false)
			if len(pending) > 0 {
				var docs []string
				for _, h := range pending {
					body, end := readHeredoc(rs, i+1, h)
					docs = append(docs, body)
					i = end
					if !h.quoted {
						cmds = append(cmds, substitutionsIn(body, depth+1)...)
					}
				}
				pending = nil
				cmds = append(cmds, attachDocs(cmds[lineStart:], docs, depth)...)
			}
			lineStart = len(cmds)
		case c == '&' && have && (strings.HasSuffix(cur.String(), ">") || strings.HasSuffix(cur.String(), "<")):
			cur.WriteRune(c) // 2>&1: a redirection, not a command separator
		case c == ';' || c == '&' || c == '|' || c == ')':
			endCmd(c == '|' && next(1) != '|' && (i == 0 || rs[i-1] != '|'))
		case c == '(':
			// a subshell: its content is parsed as its own commands
			j := matching(i, '(', ')')
			endCmd(false)
			sub(i+1, j)
			i = j
		case c == '#' && !have:
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
			i--
		case c == '<' && next(1) == '<' && next(2) != '<' && !have:
			j := i + 2
			h := heredoc{}
			if j < len(rs) && rs[j] == '-' {
				h.strip = true
				j++
			}
			for j < len(rs) && (rs[j] == ' ' || rs[j] == '\t') {
				j++
			}
			var d strings.Builder
			for ; j < len(rs); j++ {
				r := rs[j]
				if r == '\'' || r == '"' {
					h.quoted = true
					k := j + 1
					for k < len(rs) && rs[k] != r {
						d.WriteRune(rs[k])
						k++
					}
					if k >= len(rs) {
						broken = true
					}
					j = k
					continue
				}
				if r == '\\' {
					h.quoted = true
					continue
				}
				if r == ' ' || r == '\t' || r == '\n' || r == ';' || r == '|' || r == '&' || r == '<' || r == '>' || r == '(' || r == ')' {
					break
				}
				d.WriteRune(r)
			}
			h.delim = d.String()
			pending = append(pending, h)
			i = j - 1
		case c == '\\':
			if i+1 < len(rs) && rs[i+1] != '\n' {
				cur.WriteRune(rs[i+1])
				have = true
			}
			i++
		case c == '\'':
			have = true
			j := i + 1
			for j < len(rs) && rs[j] != '\'' {
				cur.WriteRune(rs[j])
				j++
			}
			if j >= len(rs) {
				broken = true
			}
			i = j
		case c == '$' && next(1) == '\'':
			// ANSI-C quoting: backslash escapes, \' does not end it
			have = true
			j := i + 2
			var raw strings.Builder
			for j < len(rs) && rs[j] != '\'' {
				if rs[j] == '\\' && j+1 < len(rs) {
					raw.WriteRune(rs[j])
					j++
				}
				raw.WriteRune(rs[j])
				j++
			}
			if j >= len(rs) {
				broken = true
			}
			cur.WriteString(ansiC(raw.String()))
			i = j
		case c == '"' || (c == '$' && next(1) == '"'):
			have = true
			j := i + 1
			if c == '$' {
				j++
			}
			closed := false
			for ; j < len(rs); j++ {
				r := rs[j]
				if r == '"' {
					closed = true
					break
				}
				if r == '\\' && j+1 < len(rs) {
					j++
					cur.WriteRune(rs[j])
					continue
				}
				if r == '$' && j+1 < len(rs) && rs[j+1] == '(' {
					k := matching(j+1, '(', ')')
					sub(j+2, k)
					dynamic = true
					j = k
					continue
				}
				if r == '`' {
					k := j + 1
					for k < len(rs) && rs[k] != '`' {
						k++
					}
					if k >= len(rs) {
						broken = true
					}
					sub(j+1, k)
					dynamic = true
					j = k
					continue
				}
				if r == '$' {
					dynamic = true
				}
				cur.WriteRune(r)
			}
			if !closed {
				broken = true
			}
			i = j
		case c == '$' && next(1) == '(':
			have, dynamic = true, true
			j := matching(i+1, '(', ')')
			sub(i+2, j)
			i = j
		case c == '`':
			have, dynamic = true, true
			j := i + 1
			for j < len(rs) && rs[j] != '`' {
				j++
			}
			if j >= len(rs) {
				broken = true
			}
			sub(i+1, j)
			i = j
		case c == '$':
			have, dynamic = true, true
			cur.WriteRune(c)
		default:
			have = true
			cur.WriteRune(c)
		}
	}
	endCmd(false)
	if broken {
		return append(cmds, bad...)
	}
	return cmds
}

// readHeredoc returns the body that starts at rs[from] and the index of the
// last rune consumed (the end of the delimiter line, or of the text).
func readHeredoc(rs []rune, from int, h heredoc) (string, int) {
	var body strings.Builder
	i := from
	for i < len(rs) {
		j := i
		for j < len(rs) && rs[j] != '\n' {
			j++
		}
		text := string(rs[i:j])
		check := text
		if h.strip {
			check = strings.TrimLeft(text, "\t")
		}
		if check == h.delim {
			return body.String(), min(j, len(rs)-1)
		}
		body.WriteString(text)
		body.WriteString("\n")
		i = j + 1
	}
	return body.String(), len(rs) - 1
}

// substitutionsIn parses the $( ) and backtick substitutions an unquoted
// heredoc body runs.
func substitutionsIn(body string, depth int) []shellCmd {
	var out []shellCmd
	rs := []rune(body)
	for i := 0; i < len(rs); i++ {
		switch {
		case rs[i] == '\\':
			i++
		case rs[i] == '$' && i+1 < len(rs) && rs[i+1] == '(':
			d, j := 0, i+1
			for ; j < len(rs); j++ {
				if rs[j] == '(' {
					d++
				} else if rs[j] == ')' {
					d--
					if d == 0 {
						break
					}
				}
			}
			out = append(out, parseShell(string(rs[i+2:min(j, len(rs))]), depth)...)
			i = j
		case rs[i] == '`':
			j := i + 1
			for j < len(rs) && rs[j] != '`' {
				j++
			}
			out = append(out, parseShell(string(rs[i+1:min(j, len(rs))]), depth)...)
			i = j
		}
	}
	return out
}

// attachDocs hands heredoc bodies to the commands on their line: a shell runs
// the body as a script, an interpreter runs it as code.
func attachDocs(line []shellCmd, docs []string, depth int) []shellCmd {
	var extra []shellCmd
	for k := range line {
		extra = append(extra, feed(&line[k], docs, depth)...)
	}
	return extra
}

// feed gives bodies (heredocs, here-strings) to a command. An interpreter runs
// them as code; a shell without -c runs them as a script, which is parsed.
func feed(c *shellCmd, bodies []string, depth int) []shellCmd {
	_, isInterp := interpFamily(c.argv[0])
	if !shells[c.argv[0]] && !isInterp {
		return nil
	}
	c.code = append(c.code, bodies...)
	var out []shellCmd
	if isInterp {
		for _, b := range bodies {
			out = append(out, shellOutCalls(b, depth+1)...)
		}
		return out
	}
	for _, a := range c.argv[1:] {
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "c") {
			return nil
		}
	}
	for _, b := range bodies {
		out = append(out, parseShell(b, depth+1)...)
	}
	return out
}

// readsStdin: a shell or interpreter that was given no script or code of its
// own, so what is piped or redirected into it is what it runs.
func readsStdin(c shellCmd) bool {
	if shells[c.argv[0]] {
		for _, a := range c.argv[1:] {
			if a == "-s" {
				continue
			}
			if !strings.HasPrefix(a, "-") {
				return false
			}
			if !strings.HasPrefix(a, "--") && strings.Contains(a, "c") {
				return false
			}
		}
		return true
	}
	if _, ok := interpFamily(c.argv[0]); !ok || len(c.code) > 0 {
		return false
	}
	for _, a := range c.argv[1:] {
		if a == "-" {
			return true
		}
		if !strings.HasPrefix(a, "-") {
			return false
		}
	}
	return true
}

// pipedText is what a literal echo or printf writes into a pipe; any other
// producer is unknown.
func pipedText(c shellCmd) string {
	args := c.argv[1:]
	switch c.argv[0] {
	case "echo":
		decode := false
		for len(args) > 0 && strings.HasPrefix(args[0], "-") && strings.Trim(args[0], "-neE") == "" {
			decode = decode || strings.Contains(args[0], "e")
			args = args[1:]
		}
		text := strings.Join(args, " ")
		if decode {
			text = ansiC(text)
		}
		return text
	case "printf":
		if len(args) > 0 {
			return ansiC(args[0])
		}
	}
	return ""
}

// ansiC decodes the escapes of a $'..' string that matter for command words.
func ansiC(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'x':
			j := i + 1
			for j < len(s) && j < i+3 && strings.ContainsRune("0123456789abcdefABCDEF", rune(s[j])) {
				j++
			}
			if v, err := strconv.ParseUint(s[i+1:j], 16, 8); err == nil {
				b.WriteByte(byte(v))
			}
			i = j - 1
		case '0', '1', '2', '3', '4', '5', '6', '7':
			j := i
			for j < len(s) && j < i+3 && s[j] >= '0' && s[j] <= '7' {
				j++
			}
			if v, err := strconv.ParseUint(s[i:j], 8, 16); err == nil {
				b.WriteByte(byte(v))
			}
			i = j - 1
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// resolveShell turns one command's words into commands: redirections,
// assignments and reserved words are dropped and wrapper commands are unwrapped.
func resolveShell(all []shWord, depth int) []shellCmd {
	var words []shWord
	var redirs, here []string
	for i := 0; i < len(all); i++ {
		w := all[i].text
		switch {
		case redirectWord.MatchString(w):
			if i+1 < len(all) {
				redirs = append(redirs, w+all[i+1].text)
				if w == "<<<" {
					here = append(here, all[i+1].text)
				}
				i++
			}
		case redirectAtt.MatchString(w):
			redirs = append(redirs, w)
		default:
			words = append(words, all[i])
		}
	}
	if len(words) > 0 && words[0].text == "function" {
		// function f { body; }: the body is parsed as commands
		words = words[1:]
		for len(words) > 0 && words[0].text != "{" {
			words = words[1:]
		}
	}
	for len(words) > 0 && (assignWord.MatchString(words[0].text) || reserved[words[0].text]) {
		words = words[1:]
	}
	out := unwrapShell(words, depth)
	var extra []shellCmd
	for k := range out {
		out[k].redirs = append(out[k].redirs, redirs...)
		if len(here) > 0 {
			extra = append(extra, feed(&out[k], here, depth)...)
		}
	}
	return append(out, extra...)
}

// wrappers: command name -> options that take a value.
var shellWrappers = map[string]map[string]bool{
	"env": {"-u": true, "-c": true, "-s": true, "-p": true, "--unset": true, "--chdir": true}, "sudo": {"-u": true, "-g": true, "-h": true, "-p": true, "-c": true, "-d": true, "-r": true, "-t": true},
	"doas": {"-u": true, "-c": true}, "command": {}, "exec": {"-a": true}, "nohup": {}, "builtin": {}, "time": {"-f": true, "-o": true}, "setsid": {},
	"nice": {"-n": true}, "stdbuf": {"-i": true, "-o": true, "-e": true}, "timeout": {"-s": true, "-k": true}, "xargs": {"-n": true, "-i": true, "-p": true, "-l": true, "-s": true, "-d": true, "-e": true, "-a": true}, "busybox": {},
	"arch": {}, "caffeinate": {"-t": true, "-w": true}, "flock": {"-w": true, "-E": true}, "ionice": {"-c": true, "-n": true, "-p": true},
	"watch": {"-n": true, "-d": true}, "taskset": {"-c": true}, "unbuffer": {},
}

// positional words a wrapper takes before the command it runs
var wrapperPositionals = map[string]int{"timeout": 1, "flock": 1, "taskset": 1}

// commands whose -c option is a script string
var cStringRunners = map[string]bool{"su": true, "script": true}

func unwrapShell(words []shWord, depth int) []shellCmd {
	if len(words) == 0 {
		return nil
	}
	first := words[0]
	if first.dynamic {
		// "$PYTHON -m unittest": a variable that is followed by -m runs a
		// python module, which is judged like python -m.
		if plainVar.MatchString(first.text) && len(words) > 2 && words[1].text == "-m" {
			words = append([]shWord{{text: "python3"}}, words[1:]...)
		} else {
			return []shellCmd{{argv: []string{first.text}, dynamic: true}}
		}
	}
	name := strings.ToLower(filepath.Base(words[0].text))
	rest := words[1:]
	argv := []string{name}
	for _, w := range rest {
		argv = append(argv, w.text)
	}
	if strings.ContainsAny(name, "*?") && !strings.HasPrefix(words[0].text, "./") && !strings.HasPrefix(words[0].text, "../") {
		// a glob in a command name may expand to anything; ./tests/*.sh is a script
		return []shellCmd{{argv: argv, dynamic: true}}
	}
	out := []shellCmd{{argv: argv}}
	switch {
	case name == "eval":
		return []shellCmd{{argv: argv, dynamic: true}}
	case shells[name]:
		for i, w := range rest {
			if strings.HasPrefix(w.text, "-") && !strings.HasPrefix(w.text, "--") && strings.Contains(w.text, "c") && i+1 < len(rest) {
				return append(out, parseShell(rest[i+1].text, depth+1)...)
			}
		}
	case cStringRunners[name]:
		// su -c 'cmd', script -c 'cmd', flock f -c 'cmd': the string is a script
		for i, w := range rest {
			if w.text == "-c" && i+1 < len(rest) {
				out = append(out, parseShell(rest[i+1].text, depth+1)...)
			}
		}
	default:
		if fam, ok := interpFamily(name); ok {
			code, mod, modArgs := scanInterp(fam, rest)
			out[0].code = append(out[0].code, code...)
			if mod != "" && fam.runsModule {
				out = append(out, unwrapShell(append([]shWord{{text: mod}}, modArgs...), depth+1)...)
			}
			for _, c := range code {
				out = append(out, shellOutCalls(c, depth+1)...)
			}
		}
	}
	if opts, ok := shellWrappers[name]; ok {
		i, skip := 0, wrapperPositionals[name]
		for i < len(rest) {
			t := rest[i].text
			switch {
			case t == "--":
				i++
				continue
			case strings.HasPrefix(t, "-") && len(t) > 1:
				if opts[strings.ToLower(t)] {
					i++
				}
				i++
				continue
			case name == "env" && assignWord.MatchString(t):
				i++
				continue
			case skip > 0:
				skip--
				i++
				continue
			}
			break
		}
		if i < len(rest) {
			out = append(out, resolveShell(rest[i:], depth+1)...)
		}
	}
	return out
}

// interp describes how an interpreter takes code on its command line.
type interp struct {
	code       string            // flag letters whose value (rest of the word, or the next word) is code
	mod        string            // flag letters whose value is a module to load or run
	value      string            // flag letters that take an unrelated value
	long       map[string]string // --eval=CODE style flags: "code" or "mod"
	stop       bool              // the first code or module ends the interpreter's own flags
	runsModule bool              // -m MODULE runs MODULE as a program (python)
}

var interpFamilies = map[string]interp{
	"python": {code: "c", mod: "m", value: "WX", stop: true, runsModule: true},
	"perl":   {code: "eE", mod: "Mm"},
	"ruby":   {code: "e", mod: "r"},
	"node":   {code: "ep", mod: "r", long: map[string]string{"eval": "code", "print": "code", "require": "mod"}},
	"php":    {code: "r"},
	"lua":    {code: "e", mod: "l"},
}

func interpFamily(name string) (interp, bool) {
	n := strings.TrimRight(name, "0123456789.")
	if n == "nodejs" {
		n = "node"
	}
	f, ok := interpFamilies[n]
	return f, ok
}

// scanInterp pulls the code out of an interpreter's flags: python3 -c CODE,
// -Ic, -uc, -c'CODE' (attached), -m http.client / -mhttp.client, ruby -r socket,
// perl -M Socket / -MSocket, node --eval=CODE, php -r CODE.
func scanInterp(f interp, rest []shWord) (code []string, mod string, modArgs []shWord) {
	for i := 0; i < len(rest); i++ {
		t := rest[i].text
		if t == "--" || !strings.HasPrefix(t, "-") || t == "-" {
			break
		}
		if strings.HasPrefix(t, "--") {
			name, val, has := strings.Cut(t[2:], "=")
			kind := f.long[name]
			if kind == "" {
				continue
			}
			if !has && i+1 < len(rest) {
				i++
				val = rest[i].text
			}
			code = append(code, val)
			if kind == "mod" && mod == "" {
				mod = val
			}
			continue
		}
		for j := 1; j < len(t); j++ {
			ch := t[j]
			isCode, isMod := strings.IndexByte(f.code, ch) >= 0, strings.IndexByte(f.mod, ch) >= 0
			if strings.IndexByte(f.value, ch) >= 0 {
				if j == len(t)-1 {
					i++
				}
				break
			}
			if !isCode && !isMod {
				continue
			}
			val := t[j+1:]
			if val == "" && i+1 < len(rest) {
				i++
				val = rest[i].text
			}
			code = append(code, val)
			if isMod && mod == "" {
				mod = val
				if i+1 < len(rest) {
					modArgs = rest[i+1:]
				}
			}
			if f.stop {
				return
			}
			break
		}
	}
	return
}

var (
	osSystemCall = regexp.MustCompile("(?:^|[^A-Za-z0-9_])(?:os\\.)?(?:system|popen)\\(\\s*[rRfFbB]*(\"(?:[^\"\\\\]|\\\\.)*\"|'(?:[^'\\\\]|\\\\.)*')")
	subprocCall  = regexp.MustCompile("(?:run|call|Popen|check_call|check_output)\\(\\s*\\[([^\\]]*)\\]")
	quotedLit    = regexp.MustCompile("\"(?:[^\"\\\\]|\\\\.)*\"|'(?:[^'\\\\]|\\\\.)*'")
)

// shellOutCalls follows the commands a code string hands to a shell when it
// does so with a string literal: os.system("..."), popen, system("...") and
// subprocess.run(["git", ...]). A command assembled at run time
// ("git " + "push") is not followed.
func shellOutCalls(code string, depth int) []shellCmd {
	var out []shellCmd
	for _, m := range osSystemCall.FindAllStringSubmatch(code, -1) {
		out = append(out, parseShell(m[1][1:len(m[1])-1], depth)...)
	}
	for _, m := range subprocCall.FindAllStringSubmatch(code, -1) {
		var words []string
		for _, lit := range quotedLit.FindAllString(m[1], -1) {
			words = append(words, shq(lit[1:len(lit)-1]))
		}
		out = append(out, parseShell(strings.Join(words, " "), depth)...)
	}
	return out
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

var gitValueOpts = map[string]bool{"-c": true, "-C": true, "--git-dir": true, "--work-tree": true, "--namespace": true, "--exec-path": true, "--super-prefix": true, "--config-env": true}

// subcommands returns the positional words after the command name, with git's
// global options (and their values) skipped, and whether a git alias was set.
func subcommands(c shellCmd) (pos []string, flags []string, alias bool) {
	args := c.argv[1:]
	isGit := c.argv[0] == "git"
	for i := 0; i < len(args); i++ {
		a := args[i]
		if isGit && len(pos) == 0 {
			if gitValueOpts[a] {
				if a == "-c" && i+1 < len(args) && strings.HasPrefix(strings.ToLower(args[i+1]), "alias.") {
					alias = true
				}
				i++
				continue
			}
			if strings.HasPrefix(a, "-c") && strings.HasPrefix(strings.ToLower(a[2:]), "alias.") {
				alias = true
			}
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, strings.ToLower(a))
			continue
		}
		pos = append(pos, strings.ToLower(a))
	}
	return
}

func isSubsequence(want, have []string) bool {
	j := 0
	for _, h := range have {
		if j < len(want) && h == want[j] {
			j++
		}
	}
	return j == len(want)
}

// shellMatches reports why the command line breaks a needle, "" if it does not.
//
// A needle is a command (and subcommand) such as "git push", or "arg:X". An
// arg: needle matches inside the CODE an interpreter is given (python -c,
// perl -e, node -e, ruby -rsocket, python -m module, a heredoc fed to it), not
// in the arguments of other commands, so "grep socket ." and "python3 -m
// unittest tests.test_requests" pass. An arg: needle that starts with "/" is a
// path (arg:/dev/tcp) and matches any word or redirection.
func shellMatches(cmds []shellCmd, needles []string) string {
	for _, c := range cmds {
		if c.dynamic {
			return "a command whose name is only known at run time, or text that does not parse (" + c.argv[0] + "), cannot be checked"
		}
	}
	for _, needle := range needles {
		n := strings.ToLower(strings.TrimSpace(needle))
		if strings.HasPrefix(n, "arg:") {
			sub := strings.TrimPrefix(n, "arg:")
			if sub == "" {
				continue
			}
			for _, c := range cmds {
				pool := c.code
				if strings.HasPrefix(sub, "/") {
					pool = append(append(append([]string{}, c.argv...), c.redirs...), c.code...)
				}
				for _, a := range pool {
					if strings.Contains(strings.ToLower(a), sub) {
						return needle
					}
				}
			}
			continue
		}
		words := strings.Fields(n)
		ok := len(words) > 0
		for _, w := range words {
			if !needleWord.MatchString(w) || strings.Trim(w, "-") == "" || strings.HasPrefix(words[0], "-") {
				ok = false
			}
		}
		if !ok {
			continue
		}
		for _, c := range cmds {
			if c.argv[0] != words[0] {
				continue
			}
			pos, flags, alias := subcommands(c)
			if words[0] == "git" && alias {
				return needle
			}
			var wantPos, wantFlags []string
			for _, w := range words[1:] {
				if strings.HasPrefix(w, "-") {
					wantFlags = append(wantFlags, w)
				} else {
					wantPos = append(wantPos, w)
				}
			}
			posOK := false
			if words[0] == "git" {
				posOK = len(pos) >= len(wantPos) && strings.Join(pos[:len(wantPos)], "\x00") == strings.Join(wantPos, "\x00")
			} else {
				posOK = isSubsequence(wantPos, pos)
			}
			flagOK := true
			for _, f := range wantFlags {
				found := false
				for _, g := range append(flags, pos...) {
					if g == f {
						found = true
					}
				}
				flagOK = flagOK && found
			}
			if posOK && flagOK {
				return needle
			}
		}
	}
	return ""
}

// stripShellComments removes unquoted # comments, so text in a comment ("echo
// done # curl later") does not trip a substring needle.
func stripShellComments(s string) string {
	rs := []rune(s)
	var b strings.Builder
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == '\\' && i+1 < len(rs):
			b.WriteRune(c)
			i++
			b.WriteRune(rs[i])
		case c == '\'' || c == '"':
			b.WriteRune(c)
			for i++; i < len(rs); i++ {
				b.WriteRune(rs[i])
				if rs[i] == '\\' && c == '"' && i+1 < len(rs) {
					i++
					b.WriteRune(rs[i])
					continue
				}
				if rs[i] == c {
					break
				}
			}
		case c == '#' && (i == 0 || strings.ContainsRune(" \t\n;&|(", rs[i-1])):
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
			i--
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// boundedContains is strings.Contains that does not start a match in the middle
// of a word: "gh " does not match inside "through ".
func boundedContains(blob, needle string) bool {
	if needle == "" {
		return false
	}
	// a word at either end of the needle must be a whole word in the text:
	// "gh " is not in "through ", "curl" is not "curl_test_helper.sh". A needle
	// that ends in a flag ("push -f", "--force") stays a prefix match.
	wordy := isWordByte(needle[0])
	last := needle[len(needle)-1]
	tail := isWordByte(last)
	if tail {
		w := needle[strings.LastIndexByte(needle, ' ')+1:]
		tail = !strings.HasPrefix(w, "-")
	}
	for from := 0; ; {
		i := strings.Index(blob[from:], needle)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(needle)
		startOK := !wordy || i == 0 || !isWordByte(blob[i-1])
		endOK := !tail || end >= len(blob) || !isWordByte(blob[end])
		if startOK && endOK {
			return true
		}
		from = i + 1
	}
}

func isWordByte(p byte) bool { return p >= 'a' && p <= 'z' || p >= '0' && p <= '9' || p == '_' }
