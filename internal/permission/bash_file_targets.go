package permission

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// ExecutionScopeArg carries dispatcher-owned runtime state. The dispatcher
// verifies that the authorized scope still matches before executing the tool.
const ExecutionScopeArg = "__gokin_execution_scope"

type bashFileTarget struct {
	path        string
	read, write bool
}

func bashFileTargets(args map[string]any, workDir string) []bashFileTarget {
	command, _ := args["command"].(string)
	if scope, ok := args[ExecutionScopeArg].(map[string]any); ok {
		if cwd, ok := scope["cwd"].(string); ok && filepath.IsAbs(cwd) {
			workDir = cwd
		}
	}
	parsed, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return nil
	}
	var targets []bashFileTarget
	add := func(raw, cwd string, read, write bool) {
		if raw == "" {
			return
		}
		if resolved, ok := absolutePermissionTarget(raw, cwd); ok {
			targets = append(targets, bashFileTarget{path: resolved, read: read, write: write})
		}
	}
	var inspect func(syntax.Node, string)
	inspect = func(node syntax.Node, cwd string) {
		syntax.Walk(node, func(node syntax.Node) bool {
			switch node := node.(type) {
			case *syntax.BinaryCmd:
				inspect(node.X, cwd)
				nextCwd := cwd
				if node.Op == syntax.AndStmt {
					if dir, ok := bashLiteralChangeDir(node.X, cwd); ok {
						nextCwd = dir
					}
				}
				inspect(node.Y, nextCwd)
				return false
			case *syntax.Redirect:
				target, ok := bashStaticWord(node.Word)
				if !ok {
					return true
				}
				switch node.Op {
				case syntax.RdrIn:
					add(target, cwd, true, false)
				case syntax.RdrInOut:
					add(target, cwd, true, true)
				case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
					add(target, cwd, false, true)
				case syntax.DplOut:
					if _, err := strconv.Atoi(target); err != nil && node.N == nil && target != "-" {
						add(target, cwd, false, true)
					}
				}
			case *syntax.CallExpr:
				if len(node.Args) == 0 {
					return true
				}
				program, ok := bashStaticWord(node.Args[0])
				if ok {
					program = filepath.Base(program)
					if operands, parents, ok := literalBashEditOperands(program, node.Args[1:]); ok {
						paths, _ := bashEditTargets(program, operands, cwd, parents)
						targets = append(targets, paths...)
						return true
					}
					for _, target := range bashProgramFileTargets(program, node.Args[1:]) {
						add(target.path, cwd, target.read, target.write)
					}
				}
			}
			return true
		})
	}
	// Each top-level literal cd may succeed or fail. Inspect subsequent
	// statements in both the launch cwd and the last known candidate.
	candidate := workDir
	for _, stmt := range parsed.Stmts {
		inspect(stmt, workDir)
		if candidate != workDir {
			inspect(stmt, candidate)
		}
		if dir, ok := bashLiteralChangeDir(stmt, candidate); ok {
			candidate = dir
		}
	}
	return targets
}

func bashLiteralChangeDir(stmt *syntax.Stmt, cwd string) (string, bool) {
	if stmt.Background || stmt.Negated {
		return "", false
	}
	if chain, ok := stmt.Cmd.(*syntax.BinaryCmd); ok && chain.Op == syntax.AndStmt {
		next, changed := bashLiteralChangeDir(chain.X, cwd)
		if !changed {
			next = cwd
		}
		if final, moves := bashLiteralChangeDir(chain.Y, next); moves {
			return final, true
		}
		return next, changed
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) != 2 {
		return "", false
	}
	name, _ := bashStaticWord(call.Args[0])
	dir, ok := bashStaticWord(call.Args[1])
	if name != "cd" || !ok || strings.HasPrefix(dir, "-") {
		return "", false
	}
	return absolutePermissionTarget(dir, cwd)
}

// IsLiteralBashChain visits simple commands joined only with &&. Literal
// NAME=value prefixes and output redirects to a file are reported separately
// from raw; duplicating stdout/stderr (2>&1) keeps the exit status and writes
// nothing. This interprets a completed command's outcome and grants no
// execution permissions.
func IsLiteralBashChain(command string, accept func(raw string, env, words []string, redirected bool) bool) bool {
	if len(command) > 64<<10 || !utf8.ValidString(command) || strings.ContainsAny(command, "\x00\r\n") {
		return false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) != 1 {
		return false
	}
	var visit func(*syntax.Stmt) bool
	visit = func(stmt *syntax.Stmt) bool {
		if stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown || stmt.Semicolon.IsValid() {
			return false
		}
		switch cmd := stmt.Cmd.(type) {
		case *syntax.BinaryCmd:
			return len(stmt.Redirs) == 0 && cmd.Op == syntax.AndStmt && visit(cmd.X) && visit(cmd.Y)
		case *syntax.CallExpr:
			if len(cmd.Args) == 0 {
				return false
			}
			var env []string
			for _, assign := range cmd.Assigns {
				value, ok := "", assign.Value == nil
				if !ok {
					value, ok = bashStaticWord(assign.Value)
				}
				if !ok || assign.Append || assign.Naked || assign.Index != nil || assign.Array != nil {
					return false
				}
				env = append(env, assign.Name.Value+"="+value)
			}
			redirected := false
			for _, redirect := range stmt.Redirs {
				switch redirect.Op {
				case syntax.RdrOut, syntax.AppOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
					if _, ok := bashStaticWord(redirect.Word); !ok {
						return false
					}
					redirected = true
				case syntax.DplOut:
					if target, _ := bashStaticWord(redirect.Word); target != "1" && target != "2" {
						return false
					}
				default:
					return false
				}
			}
			words := make([]string, len(cmd.Args))
			for i, word := range cmd.Args {
				value, ok := bashStaticWord(word)
				if !ok {
					return false
				}
				words[i] = value
			}
			return accept(command[cmd.Args[0].Pos().Offset():cmd.End().Offset()], env, words, redirected)
		default:
			return false
		}
	}
	return visit(file.Stmts[0])
}

func bashStaticWord(word *syntax.Word) (string, bool) {
	if word == nil || len(word.Parts) == 0 {
		return "", false
	}
	literal := true
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			// An escaped metacharacter is literal. Unquoted glob or tilde
			// expansion cannot be resolved without the real shell environment.
			for i := 0; i < len(part.Value); i++ {
				switch part.Value[i] {
				case '\\':
					i++
				case '*', '?', '[', '{':
					literal = false
				case '~':
					if i == 0 {
						literal = false
					}
				}
			}
		case *syntax.SglQuoted:
			literal = literal && !part.Dollar
		case *syntax.DblQuoted:
			for _, nested := range part.Parts {
				if _, ok := nested.(*syntax.Lit); !ok {
					literal = false
				}
			}
		default:
			literal = false
		}
	}
	if !literal {
		return "", false
	}
	value, err := expand.Literal(nil, word)
	return value, err == nil
}

func bashProgramFileTargets(program string, words []*syntax.Word) []bashFileTarget {
	switch program {
	case "cat", "head", "tail", "sed", "tee", "wc":
	default:
		return nil
	}
	var targets []bashFileTarget
	var inputs []string
	sedHasScript, sedInPlace, options := false, false, true
	for i := 0; i < len(words); i++ {
		value, literal := bashStaticWord(words[i])
		if !literal {
			if program == "sed" && !sedHasScript {
				sedHasScript = true
			}
			continue
		}
		if options && value == "--" {
			options = false
			continue
		}
		if options && value != "-" && strings.HasPrefix(value, "-") {
			switch {
			case (program == "head" || program == "tail") &&
				(value == "-n" || value == "-c" || value == "--lines" || value == "--bytes" ||
					program == "tail" && (value == "-s" || value == "--sleep-interval" || value == "--pid")):
				i++
			case program == "wc" && value == "--files0-from":
				if i+1 < len(words) {
					file, _ := bashStaticWord(words[i+1])
					targets = append(targets, bashFileTarget{path: file, read: true})
				}
				i++
			case program == "wc" && strings.HasPrefix(value, "--files0-from="):
				targets = append(targets, bashFileTarget{path: strings.TrimPrefix(value, "--files0-from="), read: true})
			case program == "sed":
				switch {
				case value == "-e" || value == "--expression":
					sedHasScript = true
					i++
				case value == "-f" || value == "--file":
					sedHasScript = true
					if i+1 < len(words) {
						file, _ := bashStaticWord(words[i+1])
						targets = append(targets, bashFileTarget{path: file, read: true})
					}
					i++
				case strings.HasPrefix(value, "--file="):
					sedHasScript = true
					targets = append(targets, bashFileTarget{path: strings.TrimPrefix(value, "--file="), read: true})
				case strings.HasPrefix(value, "-e") || strings.HasPrefix(value, "--expression="):
					sedHasScript = true
				case strings.HasPrefix(value, "-f"):
					sedHasScript = true
					targets = append(targets, bashFileTarget{path: strings.TrimPrefix(value, "-f"), read: true})
				case strings.HasPrefix(value, "-i") || value == "--in-place" || strings.HasPrefix(value, "--in-place="):
					sedInPlace = true
				}
			}
			continue
		}
		if program == "sed" && !sedHasScript {
			sedHasScript = true
			continue
		}
		inputs = append(inputs, value)
	}
	for _, file := range inputs {
		if file != "-" || program == "tee" {
			targets = append(targets, bashFileTarget{path: file, read: program != "tee", write: program == "tee" || sedInPlace})
		}
	}
	return targets
}

func hasBashFileRules(run RunToolRules, files FileToolPolicy) bool {
	for _, behavior := range [][]string{run.Deny, run.Ask} {
		for _, candidate := range behavior {
			if scopedBashFileRule(candidate) {
				return true
			}
		}
	}
	for _, rule := range files.Rules {
		if rule.Behavior != LevelAllow && files.InEffect(rule) && scopedBashFileRule(rule.canonical) {
			return true
		}
	}
	return false
}

func scopedBashFileRule(rule string) bool {
	name, _, scoped := strings.Cut(rule, "(")
	return scoped && isPathRuleName(name)
}

func bashTargetsMatch(ctx context.Context, targets []bashFileTarget, behavior Level, runRules []string, files FileToolPolicy, workDir string) bool {
	for _, target := range targets {
		args := map[string]any{"file_path": target.path}
		match := func(tool string) bool {
			if files.matchesRules(ctx, behavior, tool, args, workDir, true) {
				return true
			}
			for _, rule := range runRules {
				if scopedBashFileRule(rule) && temporaryToolDenyMatchesAny([]string{rule}, tool, args, workDir) {
					return true
				}
			}
			return false
		}
		if target.read && match("read") || target.write && (match("write") || behavior == LevelDeny && match("read")) {
			return true
		}
	}
	return false
}
