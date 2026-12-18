package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Path grants: folders outside the workspace the human let fs.* touch.
// "always" grants persist in <root>/.dream/grants.json, which task code can't
// reach, so an agent can't grant itself. "once" grants last for the process.

// Approver asks the human; returns "always", "once" or "" (deny).
type Approver func(path, why string) string

type grants struct {
	mu   sync.Mutex
	file string
	keep []string // real absolute paths, persisted
	temp []string // this process only
}

func loadGrants(root string) *grants {
	g := &grants{}
	if root != "" {
		g.file = filepath.Join(root, dreamDirName, "grants.json")
		if b, err := os.ReadFile(g.file); err == nil {
			json.Unmarshal(b, &g.keep)
		}
	}
	return g
}

func under(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator))
}

func (g *grants) covers(real string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, d := range append(append([]string{}, g.keep...), g.temp...) {
		if under(real, d) {
			return true
		}
	}
	return false
}

func (g *grants) add(real string, persist bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !persist || g.file == "" {
		g.temp = append(g.temp, real)
		return nil
	}
	g.keep = append(g.keep, real)
	b, err := json.MarshalIndent(g.keep, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(g.file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(g.file, b, 0o644)
}

func isHostPath(p string) bool {
	return p == "~" || strings.HasPrefix(p, "~/") || filepath.IsAbs(p)
}

// resolveHost expands ~ and resolves symlinks on the longest existing prefix.
func resolveHost(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("not an absolute path: %s", p)
	}
	full := filepath.Clean(p)
	probe, rest := full, ""
	for {
		if real, err := filepath.EvalSymlinks(probe); err == nil {
			return filepath.Join(real, rest), nil
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return full, nil
		}
		rest = filepath.Join(filepath.Base(probe), rest)
		probe = parent
	}
}

func hasDreamPart(p string) bool {
	for _, s := range strings.Split(p, string(filepath.Separator)) {
		if s == dreamDirName {
			return true
		}
	}
	return false
}

// grantedPath maps an absolute or ~ path to the host if a grant covers it.
func (e *Engine) grantedPath(p string) (string, error) {
	full, err := resolveHost(p)
	if err != nil {
		return "", err
	}
	if hasDreamPart(full) {
		return "", fmt.Errorf("no such file: %s", p)
	}
	if under(full, e.rootReal()) || e.grants.covers(full) {
		return full, nil
	}
	return "", fmt.Errorf("%s is outside the workspace; call fs.request(path, why) to ask the human for access", p)
}

func (e *Engine) requestPath(p, why string) (bool, error) {
	full, err := resolveHost(p)
	if err != nil {
		return false, fmt.Errorf("fs.request: %w", err)
	}
	if hasDreamPart(full) {
		return false, errors.New("fs.request: that folder is off limits")
	}
	if under(full, e.rootReal()) || e.grants.covers(full) {
		return true, nil
	}
	ans, err := e.approve(full, why)
	if err != nil {
		return false, err
	}
	if ans != "always" && ans != "once" {
		return false, nil
	}
	if err := e.grants.add(full, ans == "always"); err != nil {
		return false, fmt.Errorf("fs.request: saving grant: %w", err)
	}
	return true, nil
}

func (e *Engine) approve(path, why string) (string, error) {
	e.asked = true
	switch {
	case e.cfg.Approve != nil:
		return e.cfg.Approve(path, why), nil
	case e.cfg.Offline:
		if e.cfg.QRoot != "" {
			queueQuestion(e.cfg.QRoot, "replay", "grant access to "+path+"?", why)
		}
		return "", errors.New("fs.request: the human isn't here; continue without it")
	case e.cfg.Chat:
		return "", errors.New("fs.request: the human can't answer mid-task here; finish and ask them to grant " + path)
	}
	q := "allow the agent to read/write " + path
	if why != "" {
		q += " (" + why + ")"
	}
	fmt.Printf("\x1b[1;36m? %s\x1b[0m\n  [a]lways for this project / [o]nce / [N]o » ", q)
	line, ok := e.readLine()
	if !ok {
		return "", errors.New("fs.request: no input available (stdin closed)")
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "a", "always", "y", "yes":
		return "always", nil
	case "o", "once":
		return "once", nil
	}
	return "", nil
}
