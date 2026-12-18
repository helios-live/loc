package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/format"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The fs.* side of "edit with fs, not with bash": ranged reads, exact-text
// edits, grep, and gofmt on every .go write. These are the jobs the agent
// used to reach for sed/cat/grep/gofmt in exec for (see shellguard.go).

type readOpts struct {
	From    int  `json:"from"`
	To      int  `json:"to"`
	Numbers bool `json:"numbers"`
}

// sliceLines returns lines from..to (1-based, inclusive, clamped; to < 1
// means the end), each prefixed "N\t" with Numbers.
func sliceLines(text string, o readOpts) string {
	lines := strings.SplitAfter(text, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	from, to := o.From, o.To
	if from < 1 {
		from = 1
	}
	if to < 1 || to > len(lines) {
		to = len(lines)
	}
	var b strings.Builder
	for i := from; i <= to; i++ {
		if o.Numbers {
			fmt.Fprintf(&b, "%d\t", i)
		}
		b.WriteString(lines[i-1])
	}
	return b.String()
}

// formatGo gofmts .go sources. Code that doesn't parse is returned as is,
// with the parse error, so the write still happens and the agent hears why.
func formatGo(path string, src []byte) ([]byte, string) {
	if filepath.Ext(path) != ".go" {
		return src, ""
	}
	out, err := format.Source(src)
	if err != nil {
		return src, err.Error()
	}
	return out, ""
}

// writeText writes (gofmt'ed if Go), keeping an existing file's mode.
func writeText(p, text string) (fmtErr string, err error) {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(p); err == nil {
		mode = fi.Mode().Perm()
	}
	b, fmtErr := formatGo(p, []byte(text))
	return fmtErr, os.WriteFile(p, b, mode)
}

// editText replaces old with new; old must occur exactly once unless all.
func editText(text, old, new string, all bool) (string, int, error) {
	if old == "" {
		return "", 0, errors.New("old text is empty")
	}
	n := strings.Count(text, old)
	switch {
	case n == 0:
		return "", 0, errors.New("old text not found (whitespace and indentation must match exactly; re-read the lines with fs.read(path, {from, to}))")
	case n > 1 && !all:
		return "", n, fmt.Errorf("old text found %d times; include more surrounding lines to make it unique, or pass {all: true}", n)
	}
	return strings.ReplaceAll(text, old, new), n, nil
}

type grepOpts struct {
	Glob       string `json:"glob"`
	Max        int    `json:"max"`
	IgnoreCase bool   `json:"ignoreCase"`
}

type grepHit struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

const (
	grepMaxFile = 4 << 20
	grepMaxText = 300
)

// grepFiles searches regular files under dir (or dir itself if it's a file),
// skipping .git, node_modules, the dream folder and binary files. Symlinks
// are not followed, so the walk can't leave the folder it was given.
func grepFiles(dir, pattern string, o grepOpts, name func(string) string) ([]grepHit, error) {
	if o.IgnoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("bad pattern (Go regexp syntax): %v", err)
	}
	if o.Max <= 0 {
		o.Max = 200
	}
	hits := []grepHit{}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable: skip
		}
		if d.IsDir() {
			if p != dir && (d.Name() == ".git" || d.Name() == "node_modules" || d.Name() == dreamDirName) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if o.Glob != "" {
			target := d.Name()
			if strings.Contains(o.Glob, "/") {
				target, _ = filepath.Rel(dir, p)
			}
			if ok, _ := filepath.Match(o.Glob, target); !ok {
				return nil
			}
		}
		if fi, err := d.Info(); err != nil || fi.Size() > grepMaxFile {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
			return nil
		}
		for i, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSuffix(line, "\r")
			if !re.MatchString(line) {
				continue
			}
			if len(line) > grepMaxText {
				cut := grepMaxText
				for cut > 0 && !utf8.RuneStart(line[cut]) {
					cut--
				}
				line = line[:cut] + "…"
			}
			hits = append(hits, grepHit{name(p), i + 1, line})
			if len(hits) >= o.Max {
				return filepath.SkipAll
			}
		}
		return nil
	})
	return hits, err
}
