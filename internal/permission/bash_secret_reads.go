package permission

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"

	"gokin/internal/gitexec"
	"gokin/internal/security"
)

// maxRecursiveReadEntries bounds the files that one command makes the scan look
// at in searches, and separately through wildcards. The rest is not inspected.
const maxRecursiveReadEntries = 20_000

// bashWord is a shell word as far as it is known before running. pattern is the
// same text with every literal metacharacter escaped, for filepath.Glob.
type bashWord struct {
	text, pattern string
	glob, known   bool
}

type bashSecretScan struct {
	home         string
	dirs         []string // a literal cd may fail, so operands are tried in each
	found        []string
	depth        int // of nested sh -c
	seen         int // files met in searches, see maxRecursiveReadEntries
	matched      int // files that wildcards expand to
	ignoreChecks int
	piped        bool // the command reads a pipe
	lost         bool // a directory change was not understood
}

func sensitiveBashReads(args map[string]any, workDir string) []string {
	command, _ := args["command"].(string)
	if scope, ok := args[ExecutionScopeArg].(map[string]any); ok {
		if cwd, ok := scope["cwd"].(string); ok && filepath.IsAbs(cwd) {
			workDir = cwd
		}
	}
	home, _ := os.UserHomeDir()
	scan := &bashSecretScan{home: home, dirs: []string{workDir}}
	scan.command(command)
	slices.Sort(scan.found)
	return slices.Compact(scan.found)
}

func (s *bashSecretScan) command(command string) {
	parsed, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return
	}
	s.walk(parsed)
}

func (s *bashSecretScan) walk(root syntax.Node) {
	syntax.Walk(root, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.Redirect:
			if node.Op == syntax.RdrIn || node.Op == syntax.RdrInOut {
				s.file(s.word(node.Word))
			}
		case *syntax.BinaryCmd:
			switch node.Op {
			case syntax.Pipe, syntax.PipeAll:
				s.pipeToXargs(node)
				s.walk(node.X)
				outer := s.piped
				s.piped = true
				s.walk(node.Y)
				s.piped = outer
				return false
			case syntax.AndStmt:
				before, lost := len(s.dirs), s.lost
				s.lost = false
				s.walk(node.X)
				unclear := s.lost
				s.lost = lost || unclear
				if unclear || len(s.dirs) == before || !endsInChangedDir(node.X) {
					s.walk(node.Y)
					return false
				}
				// The right side runs only after cd succeeded.
				all := s.dirs
				s.dirs = slices.Clone(all[len(all)-1:])
				s.walk(node.Y)
				s.dirs = append(all, s.dirs[1:]...)
				return false
			}
		case *syntax.CallExpr:
			s.call(s.words(node))
		}
		return true
	})
}

// endsInChangedDir reports whether stmt is a cd, or an && chain with one, so that
// its success means the directory has changed.
func endsInChangedDir(stmt *syntax.Stmt) bool {
	if stmt.Negated {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.CallExpr:
		return len(cmd.Args) == 2 && cmd.Args[0].Lit() == "cd"
	case *syntax.BinaryCmd:
		return cmd.Op == syntax.AndStmt && (endsInChangedDir(cmd.X) || endsInChangedDir(cmd.Y))
	}
	return false
}

func (s *bashSecretScan) words(call *syntax.CallExpr) []bashWord {
	words := make([]bashWord, 0, len(call.Args))
	for _, word := range call.Args {
		words = append(words, s.word(word))
	}
	return words
}

func (s *bashSecretScan) word(word *syntax.Word) bashWord {
	result := bashWord{known: true}
	if word == nil {
		return bashWord{}
	}
	var text, pattern strings.Builder
	literal := func(value string) {
		text.WriteString(value)
		pattern.WriteString(escapeGlob(value))
	}
	var visit func(parts []syntax.WordPart, quoted bool)
	visit = func(parts []syntax.WordPart, quoted bool) {
		for i, part := range parts {
			switch part := part.(type) {
			case *syntax.Lit:
				value := part.Value
				if i == 0 && !quoted && text.Len() == 0 && (value == "~" || strings.HasPrefix(value, "~/")) {
					literal(s.home)
					value = value[1:]
				}
				start := 0 // of the text not written yet
				for j := 0; j < len(value); j++ {
					c := value[j]
					switch {
					case c == '\\' && j+1 < len(value) && (!quoted || strings.IndexByte("$`\"\\\n", value[j+1]) >= 0):
						literal(value[start:j])
						j++ // the next character is ordinary text
						start = j
					case !quoted && strings.IndexByte("*?[]", c) >= 0:
						literal(value[start:j])
						start = j + 1
						result.glob = result.glob || c != ']'
						text.WriteByte(c)
						pattern.WriteByte(c)
					}
				}
				literal(value[start:])
			case *syntax.SglQuoted:
				literal(part.Value)
			case *syntax.DblQuoted:
				visit(part.Parts, true)
			case *syntax.ParamExp:
				plain := part.Param != nil && !part.Excl && !part.Length && part.Index == nil && part.Slice == nil && part.Repl == nil && part.Exp == nil
				switch {
				case plain && part.Param.Value == "HOME":
					literal(s.home)
				case plain && part.Param.Value == "PWD":
					literal(s.dirs[len(s.dirs)-1])
				default:
					result.known = false
				}
			default:
				result.known = false
			}
		}
	}
	visit(word.Parts, false)
	if !result.known {
		return bashWord{}
	}
	result.text, result.pattern = text.String(), pattern.String()
	return result
}

func escapeGlob(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	for i := range len(text) { // the metacharacters are single bytes
		if strings.IndexByte(`*?[]\`, text[i]) >= 0 {
			out.WriteByte('\\')
		}
		out.WriteByte(text[i])
	}
	return out.String()
}

// wrapperValueOptions lists commands that run another command, with those of
// their options that take a separate value.
var wrapperValueOptions = map[string]string{
	"command": "", "builtin": "", "exec": "-a", "nohup": "", "time": "-f -o",
	"sudo": "-u -g -h -p -C -T -r -t", "env": "-u -C -S", "nice": "-n", "timeout": "-s -k",
	"xargs": "-n -I -P -L -d -s -E -a -J -R",
}

func unwrapBashCommand(words []bashWord) []bashWord {
	for len(words) > 1 {
		name := filepath.Base(words[0].text)
		values, ok := wrapperValueOptions[name]
		if !ok {
			break
		}
		words = words[1:]
		for len(words) > 0 {
			text := words[0].text
			if strings.HasPrefix(text, "-") && slices.Contains(strings.Fields(values), text) && len(words) > 1 {
				words = words[2:]
			} else if strings.HasPrefix(text, "-") || (name == "env" || name == "sudo") && strings.Contains(text, "=") {
				words = words[1:]
			} else {
				break
			}
		}
		if name == "timeout" && len(words) > 0 {
			words = words[1:] // the duration
		}
	}
	return words
}

func printsWholeFiles(program string) bool {
	switch program {
	case "cat", "tac", "nl", "head", "tail", "less", "more", "bat", "cut", "sort", "uniq", "paste", "od", "xxd", "hexdump",
		"strings", "base64", "diff", "cmp", "fold", "rev", "column", "zcat", "gzcat", "bzcat", "xzcat", "scp", "rsync":
		return true
	}
	return false
}

func (s *bashSecretScan) call(words []bashWord) {
	if len(words) > 0 && filepath.Base(words[0].text) == "xargs" {
		piped := s.piped
		s.piped = false // the pipe holds the operands
		defer func() { s.piped = piped }()
	}
	words = unwrapBashCommand(words)
	if len(words) == 0 {
		return
	}
	program, args := filepath.Base(words[0].text), words[1:]
	switch program {
	case "pushd", "popd":
		s.lost = true
	case "cd":
		if len(args) != 1 || !args[0].known || args[0].text == "-" {
			s.lost = true
		} else {
			if dir, ok := absolutePermissionTarget(args[0].text, s.dirs[len(s.dirs)-1]); ok {
				s.dirs = append(s.dirs, dir)
			}
		}
	case "sh", "bash", "zsh", "dash", "ksh":
		for i, arg := range args {
			if strings.HasPrefix(arg.text, "-") && !strings.HasPrefix(arg.text, "--") && strings.HasSuffix(arg.text, "c") && i+1 < len(args) && s.depth < 3 {
				s.depth++
				s.command(args[i+1].text)
				s.depth--
				break
			}
		}
	case "git":
		s.git(args)
	case "grep", "egrep", "fgrep":
		s.grep(args)
	case "rg", "ag":
		s.ripgrep(args, program == "ag")
	case "sed":
		options := parseBashOptions(args, "-e -f --expression --file")
		if !options.any("-i", "-I", "--in-place") { // an in-place edit prints nothing
			s.afterScript(options, "-e", "-f", "--expression", "--file")
		}
	case "awk", "gawk", "mawk":
		s.afterScript(parseBashOptions(args, "-F -v -f --file --assign --field-separator"), "-f", "--file")
	case "perl", "ruby":
		s.afterScript(parseBashOptions(args, "-e -E -I -M"), "-e", "-E")
	case "jq":
		s.jq(args)
	case "yq":
		options := parseBashOptions(args, "-p -o -I --input-format --output-format --indent")
		if len(options.operands) > 0 && slices.Contains([]string{"e", "eval", "ea", "eval-all"}, options.operands[0].text) {
			options.operands = options.operands[1:]
		}
		s.afterScript(options)
	case "find":
		s.find(args)
	case "curl":
		for i, arg := range args {
			if _, file, ok := cutLast(arg.text, "@"); ok {
				s.path(file)
			}
			if i > 0 && (args[i-1].text == "-T" || args[i-1].text == "--upload-file") {
				s.file(arg)
			}
		}
	case "dd":
		for _, arg := range args {
			if file, ok := strings.CutPrefix(arg.text, "if="); ok {
				s.path(file)
			}
		}
	default:
		if !printsWholeFiles(program) {
			return
		}
		var excludes []string // options which name what is left out
		switch program {
		case "rsync":
			excludes = []string{"--exclude", "--include", "--filter", "-f"}
		case "diff":
			excludes = []string{"--exclude", "-x"}
		}
		for i, arg := range args {
			name, value, attached := strings.Cut(arg.text, "=")
			if slices.Contains(excludes, name) || i > 0 && slices.Contains(excludes, args[i-1].text) {
				continue
			}
			if attached && strings.HasPrefix(arg.text, "-") {
				s.path(value)
			} else {
				s.file(arg)
			}
		}
	}
}

func cutLast(text, separator string) (before, after string, found bool) {
	if i := strings.LastIndex(text, separator); i >= 0 {
		return text[:i], text[i+len(separator):], true
	}
	return text, "", false
}

type bashOptions struct {
	values   map[string][]string
	operands []bashWord
}

func (o bashOptions) any(names ...string) bool {
	return slices.ContainsFunc(names, func(name string) bool { _, ok := o.values[name]; return ok })
}

func (o bashOptions) all(names ...string) []string {
	var values []string
	for _, name := range names {
		values = append(values, o.values[name]...)
	}
	return values
}

// parseBashOptions separates options from operands. withValue names the options
// that take a value, attached or as the next word.
func parseBashOptions(args []bashWord, withValue string) bashOptions {
	takesValue := strings.Fields(withValue)
	result := bashOptions{values: make(map[string][]string)}
	for i := 0; i < len(args); i++ {
		text := args[i].text
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i].text
			}
			return ""
		}
		switch {
		case text == "--":
			result.operands = append(result.operands, args[i+1:]...)
			return result
		case strings.HasPrefix(text, "--"):
			name, value, attached := strings.Cut(text, "=")
			if !attached && slices.Contains(takesValue, name) {
				value = next()
			}
			result.values[name] = append(result.values[name], value)
		case len(text) > 1 && text[0] == '-':
			for j := 1; j < len(text); j++ {
				name, value := "-"+text[j:j+1], ""
				if slices.Contains(takesValue, name) {
					if value = text[j+1:]; value == "" {
						value = next()
					}
					j = len(text)
				}
				result.values[name] = append(result.values[name], value)
			}
		default:
			result.operands = append(result.operands, args[i])
		}
	}
	return result
}

// afterScript inspects the operands of a program whose first operand is a script
// or pattern, unless one of the options already supplied it.
func (s *bashSecretScan) afterScript(options bashOptions, suppliedBy ...string) []bashWord {
	files := options.operands
	if !options.any(suppliedBy...) && len(files) > 0 {
		files = files[1:]
	}
	for _, file := range files {
		s.file(file)
	}
	return files
}

func (s *bashSecretScan) jq(args []bashWord) {
	var rest []bashWord
	for i := 0; i < len(args); i++ {
		switch args[i].text {
		case "--arg", "--argjson":
			i += 2
		case "--slurpfile", "--rawfile":
			if i+2 < len(args) {
				s.file(args[i+2])
			}
			i += 2
		default:
			rest = append(rest, args[i])
		}
	}
	s.afterScript(parseBashOptions(rest, "-f -L --from-file --indent"), "-f", "--from-file")
}

// Options with which a search prints names or numbers instead of content.
var (
	grepNamesOnly    = []string{"-l", "-L", "-c", "-q", "--files-with-matches", "--files-without-match", "--count", "--quiet", "--silent"}
	ripgrepNamesOnly = []string{"-l", "-c", "-q", "--files", "--files-with-matches", "--files-without-match", "--count", "--count-matches", "--quiet"}
)

func (s *bashSecretScan) grep(args []bashWord) {
	options := parseBashOptions(args, "-e -f -m -A -B -C -d -D --regexp --file --max-count --after-context --before-context --context"+
		" --include --exclude --exclude-dir --exclude-from --label --directories --devices --binary-files")
	if options.any(grepNamesOnly...) {
		return
	}
	files := s.afterScript(options, "-e", "-f", "--regexp", "--file")
	if !options.any("-r", "-R", "--recursive", "--dereference-recursive") {
		return
	}
	include, exclude, skip := options.all("--include"), options.all("--exclude"), options.all("--exclude-dir")
	s.search(files, func(rel string, dir bool) bool {
		name := path.Base(rel)
		if dir {
			return !matchesAny(skip, name)
		}
		return (len(include) == 0 || matchesAny(include, name)) && !matchesAny(exclude, name)
	})
}

func (s *bashSecretScan) ripgrep(args []bashWord, ag bool) {
	options := parseBashOptions(args, "-e -f -g -t -T -A -B -C -m -j -r -M -E -d --regexp --file --glob --iglob --type --type-not --replace"+
		" --max-count --max-depth --threads --sort --sortr --max-columns --max-filesize --encoding --context --after-context --before-context"+
		" --ignore-file --pre --colors --type-add")
	if options.any(ripgrepNamesOnly...) {
		return
	}
	files := s.afterScript(options, "-e", "-f", "--regexp", "--file")
	if len(files) == 0 && s.piped {
		return // reads the pipe
	}
	unrestricted := len(options.all("-u", "--unrestricted"))
	hidden := options.any("-.", "--hidden") || unrestricted > 1 || ag && unrestricted > 0
	depth := maxRecursiveReadEntries
	for _, value := range options.all("-d", "--max-depth") {
		if limit, err := strconv.Atoi(value); err == nil {
			depth = limit
		}
	}
	types := options.all("-t", "--type")
	var include, exclude []string
	for _, glob := range options.all("-g", "--glob", "--iglob") {
		if negated, ok := strings.CutPrefix(glob, "!"); ok {
			exclude = append(exclude, negated)
		} else {
			include = append(include, glob)
		}
	}
	matches := func(patterns []string, rel string) bool {
		return matchesAny(patterns, path.Base(rel)) || matchesAny(patterns, rel) || slices.ContainsFunc(patterns, func(pattern string) bool {
			ok, _ := path.Match(path.Base(pattern), path.Base(rel))
			return ok && strings.Contains(pattern, "**")
		})
	}
	before := len(s.found)
	if !options.any("-u", "--no-ignore", "--no-ignore-vcs", "--unrestricted") {
		defer func() { s.found = append(s.found[:before], s.withoutIgnored(s.found[before:], files)...) }()
	}
	s.search(files, func(rel string, dir bool) bool {
		level := strings.Count(rel, "/") + 1
		if level > depth || dir && level == depth || !hidden && strings.HasPrefix(path.Base(rel), ".") || matches(exclude, rel) {
			return false
		}
		return dir || (len(include) == 0 || matches(include, rel)) &&
			(len(types) == 0 || slices.Contains(types, strings.TrimPrefix(path.Ext(rel), ".")))
	})
}

// withoutIgnored drops the files that ripgrep skips because Git ignores them.
// It does search a directory that is ignored itself but named as an operand, or
// is the current one. Whatever cannot be determined stays.
func (s *bashSecretScan) withoutIgnored(paths []string, operands []bashWord) []string {
	if len(paths) == 0 {
		return nil
	}
	if len(operands) == 0 {
		operands = []bashWord{{text: ".", known: true}}
	}
	var roots []string
	for _, operand := range operands {
		roots = append(roots, s.expand(operand)...)
	}
	roots = s.gitIgnored(roots)
	ignored := s.gitIgnored(paths)
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool {
		return slices.Contains(ignored, path) &&
			!slices.ContainsFunc(roots, func(root string) bool { return permissionPathWithin(path, root) })
	})
}

func (s *bashSecretScan) gitIgnored(paths []string) []string {
	if s.ignoreChecks++; s.ignoreChecks > 20 {
		return nil // each one starts Git
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := gitexec.CommandContext(ctx, "check-ignore", "--no-index", "-z", "--stdin")
	cmd.Dir = s.dirs[len(s.dirs)-1]
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\x00"))
	out, _ := cmd.Output() // it fails when nothing is ignored or outside a repository
	return strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 })
}

func matchesAny(patterns []string, name string) bool {
	return slices.ContainsFunc(patterns, func(pattern string) bool {
		ok, _ := path.Match(strings.Trim(pattern, "/"), name)
		return ok
	})
}

func (s *bashSecretScan) find(args []bashWord) {
	exec := slices.IndexFunc(args, func(arg bashWord) bool {
		return arg.text == "-exec" || arg.text == "-execdir" || arg.text == "-ok" || arg.text == "-okdir"
	})
	if exec >= 0 && readsOperands(args[exec+1:]) {
		s.findMatches(args)
	}
}

func readsOperands(words []bashWord) bool {
	words = unwrapBashCommand(words)
	if len(words) == 0 {
		return false
	}
	program := filepath.Base(words[0].text)
	switch program {
	case "grep", "egrep", "fgrep":
		return !parseBashOptions(words[1:], "-e -f -m -A -B -C").any(grepNamesOnly...)
	case "rg":
		return !parseBashOptions(words[1:], "-e -f -g -t -T -A -B -C -m -j -r -M -E -d").any(ripgrepNamesOnly...)
	}
	return printsWholeFiles(program) || slices.Contains([]string{"awk", "gawk", "perl"}, program) ||
		program == "sed" && !parseBashOptions(words[1:], "-e -f").any("-i", "-I", "--in-place")
}

func (s *bashSecretScan) findMatches(args []bashWord) {
	roots, names := []bashWord{}, []string{}
	for i, arg := range args {
		if strings.HasPrefix(arg.text, "-") || arg.text == "(" || arg.text == "!" {
			break
		}
		roots = append(roots, args[i])
	}
	depth := -1
	for i := 1; i < len(args); i++ {
		if args[i-1].text == "-maxdepth" {
			if n, err := strconv.Atoi(args[i].text); err == nil {
				depth = n
			}
		}
		if (args[i-1].text == "-name" || args[i-1].text == "-iname") && (i < 2 || args[i-2].text != "!" && args[i-2].text != "-not") {
			names = append(names, args[i].text)
		}
	}
	s.search(roots, func(rel string, dir bool) bool {
		if level := strings.Count(rel, "/") + 1; depth >= 0 && (level > depth || dir && level == depth) {
			return false
		}
		return dir || len(names) == 0 || matchesAny(names, path.Base(rel))
	})
}

// pipeToXargs covers file names passed through a pipe: find … | xargs cat.
func (s *bashSecretScan) pipeToXargs(pipe *syntax.BinaryCmd) {
	left, leftOK := pipe.X.Cmd.(*syntax.CallExpr)
	right, rightOK := pipe.Y.Cmd.(*syntax.CallExpr)
	if !leftOK || !rightOK {
		return
	}
	names, reader := unwrapBashCommand(s.words(left)), s.words(right)
	if len(names) == 0 || len(reader) == 0 || filepath.Base(reader[0].text) != "xargs" || !readsOperands(reader) {
		return
	}
	switch filepath.Base(names[0].text) {
	case "find":
		s.findMatches(names[1:])
	case "echo", "printf", "ls":
		for _, name := range names[1:] {
			s.file(name)
		}
	}
}

func (s *bashSecretScan) git(args []bashWord) {
	dirs := s.dirs
	defer func() { s.dirs = dirs }()
	for len(args) > 0 && strings.HasPrefix(args[0].text, "-") {
		if len(args) > 1 && slices.Contains([]string{"-C", "-c", "--git-dir", "--work-tree", "--namespace"}, args[0].text) {
			if args[0].text == "-C" {
				if dir, ok := absolutePermissionTarget(args[1].text, s.dirs[len(s.dirs)-1]); ok {
					s.dirs = []string{dir}
				}
			}
			args = args[1:]
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return
	}
	subcommand, args := args[0].text, args[1:]
	options := parseBashOptions(args, "-n -L -S -G -U -O --format --pretty --since --until --author --grep")
	switch subcommand {
	case "grep":
		s.grep(args)
		return
	case "log":
		if !options.any("-p", "-u", "-L", "--patch") {
			return
		}
	case "show", "diff", "cat-file", "blame", "annotate":
		// A blob (REV:path) is printed whatever the diff format.
		blob := slices.ContainsFunc(options.operands, func(arg bashWord) bool {
			return strings.Contains(strings.TrimLeft(arg.text, ":"), ":")
		})
		if !blob && !options.any("-p", "-u", "--patch") &&
			options.any("--stat", "--name-only", "--name-status", "--shortstat", "--numstat", "--check") {
			return
		}
	default:
		return
	}
	afterDashes := false
	for _, arg := range args {
		if arg.text == "--" {
			afterDashes = true
			continue
		}
		// REV:path and a path after -- may name a file that exists only in history.
		_, file, committed := cutLast(arg.text, ":")
		if afterDashes {
			if excludedPathspec(arg.text) {
				continue
			}
			file, committed = arg.text, true
			if _, rest, magic := strings.Cut(arg.text, ")"); magic && strings.HasPrefix(arg.text, ":(") {
				file = rest
			}
		}
		if sensitive, _ := security.ClassifySensitivePath(file); committed && sensitive {
			if path, ok := absolutePermissionTarget(file, s.dirs[0]); ok {
				s.found = append(s.found, path)
			}
		}
		s.file(arg)
	}
}

// excludedPathspec reports a Git pathspec that leaves files out: ":!x", ":^x"
// or ":(exclude)x".
func excludedPathspec(text string) bool {
	if strings.HasPrefix(text, ":!") || strings.HasPrefix(text, ":^") {
		return true
	}
	magic, _, ok := strings.Cut(text, ")")
	return ok && strings.HasPrefix(magic, ":(") && slices.Contains(strings.Split(magic[2:], ","), "exclude")
}

func (s *bashSecretScan) path(text string) {
	s.file(bashWord{text: text, pattern: escapeGlob(text), known: true})
}

// file reports the operand, or what it expands to, if it is a sensitive file.
func (s *bashSecretScan) file(word bashWord) {
	for _, match := range s.expand(word) {
		if word.glob {
			if s.matched++; s.matched > maxRecursiveReadEntries {
				return
			}
		}
		if info, err := os.Stat(match); err == nil && !info.IsDir() && sensitiveFile(match) {
			s.found = append(s.found, match)
		}
	}
}

func (s *bashSecretScan) expand(word bashWord) []string {
	if !word.known || word.text == "" {
		return nil
	}
	var paths []string
	for _, dir := range s.dirs {
		if !word.glob {
			if path, ok := absolutePermissionTarget(word.text, dir); ok {
				paths = append(paths, path)
			}
			continue
		}
		pattern := word.pattern
		if !filepath.IsAbs(word.text) {
			if dir == "" {
				continue
			}
			pattern = escapeGlob(dir) + "/" + pattern
		}
		matches, _ := filepath.Glob(pattern)
		for _, match := range matches {
			if shellMatchesDotfiles(pattern, match) {
				paths = append(paths, match)
			}
		}
	}
	return paths
}

// shellMatchesDotfiles applies the shell rule that filepath.Glob lacks: a
// wildcard does not match a leading dot.
func shellMatchesDotfiles(pattern, match string) bool {
	patterns, names := strings.Split(filepath.Clean(pattern), "/"), strings.Split(match, "/")
	if len(patterns) != len(names) {
		return true
	}
	for i, name := range names {
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(patterns[i], ".") {
			return false
		}
	}
	return true
}

// search walks the directories among the operands, or the current directory if
// there are none. keep decides, for a path relative to its root, whether the
// program would read a file or enter a directory.
func (s *bashSecretScan) search(operands []bashWord, keep func(rel string, dir bool) bool) {
	if len(operands) == 0 {
		operands = []bashWord{{text: ".", known: true}}
	}
	for _, operand := range operands {
		for _, root := range s.expand(operand) {
			if s.seen++; s.seen > maxRecursiveReadEntries {
				return
			}
			resolved, err := filepath.EvalSymlinks(root)
			if err != nil {
				continue
			}
			_ = filepath.WalkDir(resolved, func(file string, entry fs.DirEntry, err error) error {
				if s.seen++; s.seen > maxRecursiveReadEntries {
					return filepath.SkipAll
				}
				if err != nil || file == resolved {
					return nil
				}
				rel, _ := filepath.Rel(resolved, file)
				if entry.IsDir() {
					// Keys below these directories are samples, not credentials.
					switch entry.Name() {
					case ".git", "node_modules", "vendor", "testdata", "fixtures", "__fixtures__", "site-packages", "venv", ".venv":
						return filepath.SkipDir
					}
					if !keep(filepath.ToSlash(rel), true) {
						return filepath.SkipDir
					}
					return nil
				}
				if sensitive, _ := security.ClassifySensitivePath(file); sensitive && entry.Type().IsRegular() && keep(filepath.ToSlash(rel), false) {
					s.found = append(s.found, filepath.Join(root, rel))
				}
				return nil
			})
		}
	}
}

func sensitiveFile(path string) bool {
	if sensitive, _ := security.ClassifySensitivePath(path); sensitive {
		return true
	}
	resolved, err := resolvePermissionPath(path)
	if err != nil {
		return false
	}
	sensitive, _ := security.ClassifySensitivePath(resolved)
	return sensitive
}
