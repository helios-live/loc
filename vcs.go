package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	v8 "github.com/tommie/v8go"
)

// Version control globals, installed only when enabled (serve mode, or
// -git): they let the agent clone our repos into the workspace, change
// them and open PRs.
//
//	git(dir, ...args) -> Promise<stdout>   runs the git binary (no shell) in
//	                                a workspace folder; rejects with stderr
//	gitea(method, path, body?)      Gitea REST API, /api/v1 + path (Promise)
//	gitSync / giteaSync             the same, blocking
//
// git is not a shell, but git can be talked into running commands (hooks,
// config, ext:: transports, pagers). Those doors are shut here: hooks
// point nowhere, config and -c are refused, ext:: is off, and fs.write
// can't touch anything under a .git folder. That keeps honest mistakes out;
// it is not a hard sandbox.

const (
	gitTimeout = 5 * time.Minute
	gitMaxOut  = 1 << 20
)

// gitBlockedCmds can run arbitrary commands or rewrite config.
var gitBlockedCmds = map[string]bool{
	"config": true, "filter-branch": true, "difftool": true, "mergetool": true,
	"bisect": true, "instaweb": true, "daemon": true, "credential": true,
	"credential-cache": true, "credential-store": true, "submodule": true,
	"upload-pack": true, "receive-pack": true, "shell": true, "web--browse": true,
	"remote-ext": true, "help": true,
}

func gitArgsOK(args []string) error {
	if len(args) == 0 {
		return errors.New("git: missing subcommand")
	}
	sub := args[0]
	if strings.HasPrefix(sub, "-") {
		return fmt.Errorf("git: global options are not allowed (%s); pass the subcommand first", sub)
	}
	if gitBlockedCmds[sub] {
		return fmt.Errorf("git %s is not allowed here", sub)
	}
	for _, a := range args[1:] {
		low := strings.ToLower(a)
		for _, bad := range []string{"--exec", "--upload-pack", "--receive-pack", "--config", "--git-dir", "--work-tree", "--open-files-in-pager", "--ext-diff", "--textconv"} {
			if low == bad || strings.HasPrefix(low, bad+"=") {
				return fmt.Errorf("git: %s is not allowed here", a)
			}
		}
		switch a {
		case "-c", "-C", "-O", "-x":
			return fmt.Errorf("git: %s is not allowed here", a)
		case "-u":
			if sub == "clone" || sub == "fetch" || sub == "pull" || sub == "ls-remote" || sub == "archive" {
				return fmt.Errorf("git %s: -u is not allowed here", sub)
			}
		}
		if strings.HasPrefix(low, "ext::") {
			return errors.New("git: ext:: transports are not allowed")
		}
	}
	return nil
}

func (e *Engine) installVCS() {
	g := e.ctx.Global()

	// Arguments are read here, on the engine's goroutine; the work itself
	// (runGit, giteaCall) touches no V8, so the async forms run it in the
	// background and many can be in flight at once.
	gitArgs := func(info *v8.FunctionCallbackInfo) (string, []string, error) {
		dirArg, err := argStr(info, 0, "dir")
		if err != nil {
			return "", nil, err
		}
		dir, err := e.safePath(dirArg)
		if err != nil {
			return "", nil, err
		}
		var args []string
		for _, a := range info.Args()[1:] {
			if a.IsArray() {
				var more []string
				if err := e.fromJS(a, &more); err != nil {
					return "", nil, err
				}
				args = append(args, more...)
				continue
			}
			args = append(args, a.String())
		}
		if err := gitArgsOK(args); err != nil {
			return "", nil, err
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", nil, e.fsErr(err)
		}
		return dir, args, nil
	}
	g.Set("git", e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		dir, args, err := gitArgs(info)
		if err != nil {
			return nil, err
		}
		return e.async(func() (any, error) { return runGit(dir, args) })
	}))
	g.Set("gitSync", e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		dir, args, err := gitArgs(info)
		if err != nil {
			return nil, err
		}
		out, err := runGit(dir, args)
		if err != nil {
			return nil, err
		}
		return v8.NewValue(e.iso, out)
	}))

	giteaArgs := func(info *v8.FunctionCallbackInfo) (string, string, *string, error) {
		method, err := argStr(info, 0, "method")
		if err != nil {
			return "", "", nil, err
		}
		path, err := argStr(info, 1, "path")
		if err != nil {
			return "", "", nil, err
		}
		var body *string
		if a := arg(info, 2); a != nil && !a.IsUndefined() && !a.IsNull() {
			s := a.String()
			if !a.IsString() {
				if s, err = v8.JSONStringify(e.ctx, a); err != nil {
					return "", "", nil, err
				}
			}
			body = &s
		}
		return method, path, body, nil
	}
	g.Set("gitea", e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		method, path, body, err := giteaArgs(info)
		if err != nil {
			return nil, err
		}
		return e.async(func() (any, error) { return giteaCall(method, path, body) })
	}))
	g.Set("giteaSync", e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		method, path, body, err := giteaArgs(info)
		if err != nil {
			return nil, err
		}
		v, err := giteaCall(method, path, body)
		if err != nil {
			return nil, err
		}
		if v == nil {
			return v8.Null(e.iso), nil
		}
		return e.toJS(v)
	}))
}

// gitLocks keeps two git commands off the same folder at once (they'd
// fight over index.lock); different repos, and clones, run in parallel.
var (
	gitLocksMu sync.Mutex
	gitLocks   = map[string]*sync.Mutex{}
)

func gitLock(dir string) *sync.Mutex {
	gitLocksMu.Lock()
	defer gitLocksMu.Unlock()
	if gitLocks[dir] == nil {
		gitLocks[dir] = &sync.Mutex{}
	}
	return gitLocks[dir]
}

// runGit runs one git command in dir with the guards above; no V8.
func runGit(dir string, args []string) (string, error) {
	if args[0] != "clone" {
		l := gitLock(dir)
		l.Lock()
		defer l.Unlock()
	}
	full := append([]string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "protocol.ext.allow=never",
		"-c", "core.fsmonitor=false",
		"-c", "core.pager=cat",
		"--no-pager",
	}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_EDITOR=true",
		"GIT_SEQUENCE_EDITOR=true",
		"GIT_PAGER=cat",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
	)
	// HTTPS to our Gitea authenticates with the token, kept out of
	// .git/config (it rides in the environment only).
	if tok := giteaToken(); tok != "" {
		cmd.Env = append(cmd.Env,
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http."+giteaBase()+"/.extraheader",
			"GIT_CONFIG_VALUE_0=Authorization: token "+tok,
		)
	}
	if n := os.Getenv("LOC_GIT_NAME"); n != "" {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME="+n, "GIT_COMMITTER_NAME="+n)
	}
	if m := os.Getenv("LOC_GIT_EMAIL"); m != "" {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_EMAIL="+m, "GIT_COMMITTER_EMAIL="+m)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	runErr := cmd.Run()
	so := capText(out.String())
	if runErr != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(so)
		}
		if ctx.Err() != nil {
			msg = "timed out after " + gitTimeout.String()
		}
		return "", fmt.Errorf("git %s: %s", args[0], capText(msg))
	}
	// Progress (clone, push) goes to stderr; PR links from AGit pushes
	// too, so hand it back when there's no stdout.
	if strings.TrimSpace(so) == "" {
		so = capText(errb.String())
	}
	return so, nil
}

// giteaCall is one Gitea API request; parsed JSON, text, or nil. No V8.
func giteaCall(method, path string, body *string) (any, error) {
	token := giteaToken()
	if token == "" {
		return nil, errors.New("gitea: no token configured (LOC_GITEA_TOKEN)")
	}
	var rd io.Reader
	if body != nil {
		rd = strings.NewReader(*body)
	}
	req, err := http.NewRequest(strings.ToUpper(method), giteaBase()+"/api/v1/"+strings.TrimLeft(path, "/"), rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitea: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("gitea %s %s: %d %s", method, path, resp.StatusCode, capText(strings.TrimSpace(string(b))))
	}
	if len(b) == 0 {
		return nil, nil
	}
	var v any
	if json.Unmarshal(b, &v) == nil {
		return v, nil
	}
	return string(b), nil
}

func giteaBase() string {
	if b := strings.TrimRight(os.Getenv("LOC_GITEA_URL"), "/"); b != "" {
		return b
	}
	return "https://git.helios.live"
}

// giteaToken: $LOC_GITEA_TOKEN, else the file $LOC_GITEA_TOKEN_FILE, else
// gitea.token next to the loc binary.
func giteaToken() string {
	if t := os.Getenv("LOC_GITEA_TOKEN"); t != "" {
		return t
	}
	f := os.Getenv("LOC_GITEA_TOKEN_FILE")
	if f == "" {
		if exe, err := os.Executable(); err == nil {
			f = filepath.Join(filepath.Dir(exe), "gitea.token")
		}
	}
	if f == "" {
		return ""
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func capText(s string) string {
	if len(s) > gitMaxOut {
		return s[:gitMaxOut] + "\n…(truncated)"
	}
	return s
}

// inGitDir reports whether a resolved path is inside a .git folder.
func inGitDir(full string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(full), "/") {
		if seg == ".git" {
			return true
		}
	}
	return false
}

const vcsPrompt = `

Version control (our Gitea at git.helios.live):
  git(dir, ...args) -> Promise<string>   runs git in a workspace folder (no shell). Clone over HTTPS (auth is automatic): git(".", "clone", "https://git.helios.live/helios/<repo>.git"); then git("<repo>", "status"). Rejects with git's stderr. config, -c, -C, hooks and submodules are not available. Commands on different repos (and clones) run at once: Promise.all(repos.map(r => git(".", "clone", url(r)))); commands on the same repo wait their turn.
  gitea(method, path, body?) -> Promise  Gitea REST API (/api/v1 + path), e.g. gitea("GET", "repos/search?q=ghost"). Resolves to parsed JSON.
  gitSync(...) / giteaSync(...)          the same, blocking, returning the value directly.

git and gitea return promises: chain steps inside (async () => { await git(...); ... })(), and run independent ones together with Promise.all.
Workflow for changing a project: clone (or fetch + reset an existing clone), branch, edit with fs.read/fs.write, commit, then open a PR with await git(repo, "push", "origin", "HEAD:refs/for/main", "-o", "title=<title>", "-o", "description=<what and why>"). The push output contains the PR link: put it in done(). Never push to main directly. Read the repo's AGENTS.md / CLAUDE.md / llms.txt first and follow it.`
