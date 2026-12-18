package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// Shell guard: exec is for building, testing, running programs and git.
// Reading, searching and editing files go through fs.* (ranged reads,
// fs.grep, fs.edit, gofmt on write; see fstools.go), so every touch of a
// file is confined to the workspace and its grants and shows up as what it
// is. exec refuses commands that read or edit files the shell way, with the
// fs.* call to use instead, unless the human allowed shell file tools for
// the project through exec.request(why).
//
// It's a guard against habit, not a sandbox: a script or an interpreter can
// still edit files. The lexer knows just enough bash to find each simple
// command's words and where output is redirected.

// shellGrant is the grants.json entry for "shell file tools allowed". It
// isn't an absolute path, so it never covers a real folder.
const shellGrant = "shell:file-tools"

const shellGrantLabel = "shell file tools in exec (cat, sed, grep, awk, tee, > redirects…)"

type shellCmd struct {
	words     []string
	afterPipe bool // stdin is the previous command's output
}

// splitShell lexes a bash script into simple commands and the files their
// output is redirected to.
func splitShell(s string) (cmds []shellCmd, redirects []string) {
	rs := []rune(s)
	var cur shellCmd
	var word strings.Builder
	inWord := false
	var heredocs []string // delimiters whose bodies start at the next newline

	flush := func() {
		if inWord {
			cur.words = append(cur.words, word.String())
			word.Reset()
			inWord = false
		}
	}
	end := func(pipe bool) {
		flush()
		if len(cur.words) > 0 {
			cmds = append(cmds, cur)
		}
		cur = shellCmd{afterPipe: pipe}
	}
	peek := func(i int) rune {
		if i < len(rs) {
			return rs[i]
		}
		return 0
	}
	// readTarget reads the word after a redirection operator starting at i;
	// returns it unquoted and the index of its last rune.
	readTarget := func(i int) (string, int) {
		for i < len(rs) && (rs[i] == ' ' || rs[i] == '\t') {
			i++
		}
		var b strings.Builder
		for ; i < len(rs); i++ {
			c := rs[i]
			if strings.ContainsRune(" \t\n;|&<>()`", c) {
				break
			}
			if c == '\'' || c == '"' {
				j := i + 1
				for j < len(rs) && rs[j] != c {
					b.WriteRune(rs[j])
					j++
				}
				i = j
				continue
			}
			b.WriteRune(c)
		}
		return b.String(), i - 1
	}

	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == '\\' && i+1 < len(rs):
			if rs[i+1] != '\n' {
				word.WriteRune(rs[i+1])
				inWord = true
			}
			i++
		case c == '\'':
			j := i + 1
			for j < len(rs) && rs[j] != '\'' {
				j++
			}
			word.WriteString(string(rs[i+1 : min(j, len(rs))]))
			i, inWord = j, true
		case c == '"':
			j := i + 1
			for j < len(rs) && rs[j] != '"' {
				if rs[j] == '\\' && j+1 < len(rs) {
					j++
				}
				word.WriteRune(rs[j])
				j++
			}
			i, inWord = j, true
		case c == '#' && !inWord:
			for i+1 < len(rs) && rs[i+1] != '\n' {
				i++
			}
		case c == '$' && peek(i+1) == '{':
			for i < len(rs) && rs[i] != '}' {
				word.WriteRune(rs[i])
				i++
			}
			word.WriteRune('}')
			inWord = true
		case c == '$' && peek(i+1) == '(':
			end(false) // command substitution: a command of its own
			i++
		case c == ' ' || c == '\t':
			flush()
		case c == '\n':
			end(false)
			for _, delim := range heredocs { // skip heredoc bodies
				for i+1 < len(rs) {
					j := i + 1
					for j < len(rs) && rs[j] != '\n' {
						j++
					}
					line := strings.TrimSpace(string(rs[i+1 : j]))
					i = j
					if line == delim {
						break
					}
				}
			}
			heredocs = nil
		case c == ';' || c == '(' || c == ')' || c == '`':
			end(false)
		case c == '|':
			if peek(i+1) == '|' {
				i++
				end(false)
			} else {
				if peek(i+1) == '&' {
					i++
				}
				end(true)
			}
		case c == '&' && peek(i+1) == '&':
			i++
			end(false)
		case c == '&' && peek(i+1) == '>':
			flush()
			i += 2
			if peek(i) == '>' {
				i++
			}
			t, j := readTarget(i)
			redirects, i = appendTarget(redirects, t), j
		case c == '&':
			end(false)
		case c == '>':
			if inWord && isDigits(word.String()) { // 2>…: the fd, not a word
				word.Reset()
				inWord = false
			}
			flush()
			i++
			if peek(i) == '>' || peek(i) == '|' {
				i++
			}
			if peek(i) == '&' { // >&2, >&- : fd duplication
				t, j := readTarget(i + 1)
				i = j
				if isDigits(t) || t == "-" {
					continue
				}
				redirects = appendTarget(redirects, t)
				continue
			}
			t, j := readTarget(i)
			redirects, i = appendTarget(redirects, t), j
		case c == '<':
			flush()
			if peek(i+1) == '<' && peek(i+2) == '<' { // here-string
				_, i = readTarget(i + 3)
			} else if peek(i+1) == '<' {
				i += 2
				if peek(i) == '-' {
					i++
				}
				t, j := readTarget(i)
				heredocs, i = append(heredocs, t), j
			} else if peek(i+1) == '(' { // process substitution
				i++
				end(false)
			} else {
				_, i = readTarget(i + 1)
			}
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	end(false)
	return cmds, redirects
}

func appendTarget(list []string, t string) []string {
	switch t {
	case "", "/dev/null", "/dev/stdout", "/dev/stderr", "/dev/tty":
		return list
	}
	return append(list, t)
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

var envAssign = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// Words that run the command after them.
var shellPrefixes = map[string]bool{
	"sudo": true, "env": true, "time": true, "nice": true, "nohup": true,
	"command": true, "builtin": true, "exec": true, "xargs": true, "timeout": true,
	"!": true, "{": true, "}": true, "if": true, "then": true, "else": true,
	"elif": true, "do": true, "while": true, "until": true,
}

type fileTool struct {
	pipeOK bool   // fine as a filter on another command's output
	hint   string // the fs.* way
}

var fileTools = map[string]fileTool{}

func init() {
	add := func(hint string, pipeOK bool, names ...string) {
		for _, n := range names {
			fileTools[n] = fileTool{pipeOK, hint}
		}
	}
	add("fs.read(path), or fs.read(path, {from, to, numbers: true}) for some lines", true, "cat", "nl", "less", "more", "bat")
	add("fs.read(path, {from, to, numbers: true})", true, "head", "tail")
	add("fs.grep(pattern, dir?, {glob, ignoreCase})", true, "grep", "egrep", "fgrep", "rg", "ag", "ack")
	add("fs.read(path, {from, to}) to read, fs.edit(path, old, new) to change", true, "sed", "gsed", "awk", "gawk", "perl")
	add("fs.write(path, text)", false, "tee")
	add("fs.edit(path, old, new)", false, "ed", "ex", "vi", "vim", "nvim", "nano", "emacs", "patch")
}

// checkShell returns why cmd is refused, or "" if it may run.
func checkShell(cmd string) string {
	var bad []string
	seen := map[string]bool{}
	note := func(s string) {
		if !seen[s] {
			seen[s] = true
			bad = append(bad, s)
		}
	}
	var check func(words []string, afterPipe bool, depth int)
	check = func(words []string, afterPipe bool, depth int) {
		k := 0
		for k < len(words) {
			w := words[k]
			if envAssign.MatchString(w) {
				k++
				continue
			}
			if shellPrefixes[w] {
				if w == "xargs" {
					afterPipe = false // xargs hands it file names
				}
				k++
				for k < len(words) && strings.HasPrefix(words[k], "-") {
					k++
				}
				if w == "timeout" && k < len(words) {
					k++ // the duration
				}
				continue
			}
			break
		}
		if k >= len(words) {
			return
		}
		name, args := filepath.Base(words[k]), words[k+1:]
		switch name {
		case "bash", "sh", "zsh":
			for j, a := range args {
				if a == "-c" && j+1 < len(args) && depth < 4 {
					cs, rd := splitShell(args[j+1])
					for _, c := range cs {
						check(c.words, c.afterPipe, depth+1)
					}
					for _, t := range rd {
						note("> " + t)
					}
				}
			}
			return
		case "find":
			for j, a := range args {
				if a == "-exec" || a == "-execdir" || a == "-ok" {
					check(args[j+1:], false, depth+1)
				}
			}
			return
		case "gofmt", "goimports":
			for _, a := range args {
				if a == "-w" {
					note(name + " -w")
				}
			}
			return
		}
		t, ok := fileTools[name]
		if !ok {
			return
		}
		inPlace := false
		for _, a := range args {
			switch name {
			case "sed", "gsed":
				inPlace = inPlace || a == "--in-place" || strings.HasPrefix(a, "-i") || strings.HasPrefix(a, "--in-place=")
			case "perl":
				inPlace = inPlace || strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "i")
			case "awk", "gawk":
				inPlace = inPlace || a == "inplace" || a == "-iinplace"
			}
		}
		if t.pipeOK && afterPipe && !inPlace {
			return
		}
		if name == "tee" {
			only := true
			for _, a := range args {
				if !strings.HasPrefix(a, "-") && appendTarget(nil, a) != nil {
					only = false
				}
			}
			if only {
				return
			}
		}
		note(name)
	}
	cmds, redirects := splitShell(cmd)
	for _, c := range cmds {
		check(c.words, c.afterPipe, 0)
	}
	for _, t := range redirects {
		note("> " + t)
	}
	if len(bad) == 0 {
		return ""
	}
	var hints []string
	for _, b := range bad {
		switch {
		case strings.HasPrefix(b, "> "):
			hints = append(hints, fmt.Sprintf("%s → fs.write(path, text), e.g. fs.write(p, exec(cmd).stdout)", b))
		case strings.HasSuffix(b, " -w"):
			hints = append(hints, b+" → not needed: fs.write and fs.edit gofmt .go files themselves")
		default:
			hints = append(hints, b+" → "+fileTools[b].hint)
		}
	}
	return "exec: refused: reading, searching and editing files goes through fs.*, not the shell:\n  " +
		strings.Join(hints, "\n  ") +
		"\nexec is for builds, tests, running programs and git; filtering their output through a pipe (| grep, | tail) is fine." +
		"\nIf fs.* truly can't do this job, exec.request(why) asks the human to allow shell file tools for this project."
}

// requestShell asks the human to allow shell file tools in exec.
func (e *Engine) requestShell(why string) (bool, error) {
	if e.grants.covers(shellGrant) {
		return true, nil
	}
	e.asked = true
	var ans string
	switch {
	case e.cfg.Approve != nil:
		ans = e.cfg.Approve(shellGrantLabel, why)
	case e.cfg.Offline:
		if e.cfg.QRoot != "" {
			queueQuestion(e.cfg.QRoot, "replay", "allow "+shellGrantLabel+"?", why)
		}
		return false, errors.New("exec.request: the human isn't here; use fs.* instead")
	case e.cfg.Chat:
		return false, errors.New("exec.request: the human can't answer mid-task here; use fs.*, or finish and ask them to allow shell file tools")
	default:
		q := "allow the agent to use " + shellGrantLabel
		if why != "" {
			q += " (" + why + ")"
		}
		fmt.Printf("\x1b[1;36m? %s\x1b[0m\n  [a]lways for this project / [o]nce / [N]o » ", q)
		line, ok := e.readLine()
		if !ok {
			return false, errors.New("exec.request: no input available (stdin closed)")
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "a", "always", "y", "yes":
			ans = "always"
		case "o", "once":
			ans = "once"
		}
	}
	if ans != "always" && ans != "once" {
		return false, nil
	}
	if err := e.grants.add(shellGrant, ans == "always"); err != nil {
		return false, fmt.Errorf("exec.request: saving grant: %w", err)
	}
	return true, nil
}
