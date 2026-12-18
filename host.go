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
	"sort"
	"strings"
	"sync"
	"time"

	v8 "github.com/tommie/v8go"
)

const (
	maxBody  = 10 << 20 // fetch response cap
	maxSleep = time.Minute
)

func (e *Engine) installHost() {
	g := e.ctx.Global()

	// ---- fs: confined to cfg.Root
	g.Set("fs", e.object(map[string]*v8.Function{
		"read": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			p, err := e.pathArg(info)
			if err != nil {
				return nil, err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return nil, e.fsErr(err)
			}
			if a := arg(info, 1); a != nil && !a.IsUndefined() && !a.IsNull() {
				var o readOpts
				if err := e.fromJS(a, &o); err != nil {
					return nil, errors.New("fs.read: options must be {from, to, numbers}")
				}
				return v8.NewValue(e.iso, sliceLines(string(b), o))
			}
			return v8.NewValue(e.iso, string(b))
		}),
		"write": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			p, err := e.pathArg(info)
			if err != nil {
				return nil, err
			}
			text, err := argStr(info, 1, "text")
			if err != nil {
				return nil, err
			}
			if e.cfg.VCS && inGitDir(p) {
				return nil, errors.New("fs.write: files inside .git are off limits; use git()")
			}
			fmtErr, err := writeText(p, text)
			if err != nil {
				return nil, e.fsErr(err)
			}
			if fmtErr != "" {
				return e.toJS(map[string]string{"gofmt": fmtErr})
			}
			return nil, nil
		}),
		"edit": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			p, err := e.pathArg(info)
			if err != nil {
				return nil, err
			}
			old, err := argStr(info, 1, "old")
			if err != nil {
				return nil, err
			}
			repl, err := argStr(info, 2, "new")
			if err != nil {
				return nil, err
			}
			var o struct {
				All bool `json:"all"`
			}
			if err := e.fromJS(arg(info, 3), &o); err != nil {
				return nil, errors.New("fs.edit: options must be {all}")
			}
			if e.cfg.VCS && inGitDir(p) {
				return nil, errors.New("fs.edit: files inside .git are off limits; use git()")
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return nil, e.fsErr(err)
			}
			text, n, err := editText(string(b), old, repl, o.All)
			if err != nil {
				return nil, fmt.Errorf("fs.edit %s: %v", argOr(info, 0), err)
			}
			fmtErr, err := writeText(p, text)
			if err != nil {
				return nil, e.fsErr(err)
			}
			res := map[string]any{"replaced": n}
			if fmtErr != "" {
				res["gofmt"] = fmtErr
			}
			return e.toJS(res)
		}),
		"grep": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			pat, err := argStr(info, 0, "pattern")
			if err != nil {
				return nil, err
			}
			dir := e.rootReal()
			if a := arg(info, 1); a != nil && !a.IsUndefined() && !a.IsNull() {
				if dir, err = e.safePath(a.String()); err != nil {
					return nil, err
				}
			}
			var o grepOpts
			if err := e.fromJS(arg(info, 2), &o); err != nil {
				return nil, errors.New("fs.grep: options must be {glob, max, ignoreCase}")
			}
			root := e.rootReal()
			hits, err := grepFiles(dir, pat, o, func(p string) string {
				if rel, err := filepath.Rel(root, p); err == nil && under(p, root) {
					return filepath.ToSlash(rel)
				}
				return p
			})
			if err != nil {
				return nil, fmt.Errorf("fs.grep: %v", e.fsErr(err))
			}
			return e.toJS(hits)
		}),
		"list": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			dir := e.rootReal()
			if a := arg(info, 0); a != nil && !a.IsUndefined() {
				var err error
				if dir, err = e.safePath(a.String()); err != nil {
					return nil, err
				}
			}
			ents, err := os.ReadDir(dir)
			if err != nil {
				return nil, e.fsErr(err)
			}
			type entry struct {
				Name string `json:"name"`
				Dir  bool   `json:"dir"`
				Size int64  `json:"size"`
			}
			out := []entry{}
			for _, d := range ents {
				if dir == e.rootReal() && d.Name() == dreamDirName {
					continue
				}
				var size int64
				if fi, err := d.Info(); err == nil && !d.IsDir() {
					size = fi.Size()
				}
				out = append(out, entry{d.Name(), d.IsDir(), size})
			}
			return e.toJS(out)
		}),
		"request": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			p, err := argStr(info, 0, "path")
			if err != nil {
				return nil, err
			}
			why := ""
			if a := arg(info, 1); a != nil && !a.IsUndefined() {
				why = a.String()
			}
			ok, err := e.requestPath(p, why)
			if err != nil {
				return nil, err
			}
			return v8.NewValue(e.iso, ok)
		}),
	}))

	// ---- fetch: async like the web's (a Promise, many requests in flight
	// at once); fetchSync blocks and returns the response directly.
	readOpts := func(info *v8.FunctionCallbackInfo) (string, fetchOpts, error) {
		var o fetchOpts
		url, err := argStr(info, 0, "url")
		if err != nil {
			return "", o, err
		}
		if err := e.fromJS(arg(info, 1), &o); err != nil {
			return "", o, fmt.Errorf("fetch: bad options: %w", err)
		}
		return url, o, nil
	}
	g.Set("fetchSync", e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		url, o, err := readOpts(info)
		if err != nil {
			return nil, err
		}
		res, err := doFetch(url, o)
		if err != nil {
			return nil, err
		}
		return e.toJS(res)
	}))
	g.Set("__fetch", e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		url, o, err := readOpts(info)
		if err != nil {
			return nil, err
		}
		return e.async(func() (any, error) { return doFetch(url, o) })
	}))
	// Response-like: r.status / r.headers / r.body, plus r.ok, r.json(), r.text().
	if _, err := e.ctx.RunScript(`globalThis.fetch = function (url, opts) {
  return __fetch(url, opts).then(function (r) {
    r.ok = r.status >= 200 && r.status < 300;
    r.json = function () { return Promise.resolve(JSON.parse(r.body)); };
    r.text = function () { return Promise.resolve(r.body); };
    return r;
  });
};`, "fetch.js"); err != nil {
		panic(err)
	}

	// ---- store: JSON key/value saved to disk, survives restarts
	g.Set("store", e.object(map[string]*v8.Function{
		"get": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			k, err := argStr(info, 0, "key")
			if err != nil {
				return nil, err
			}
			raw, ok := e.store.Get(k)
			if !ok {
				return v8.Undefined(e.iso), nil
			}
			return v8.JSONParse(e.ctx, string(raw))
		}),
		"set": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			k, err := argStr(info, 0, "key")
			if err != nil {
				return nil, err
			}
			v := arg(info, 1)
			if v == nil || v.IsUndefined() {
				return nil, e.store.Delete(k)
			}
			s, err := v8.JSONStringify(e.ctx, v)
			if err != nil {
				return nil, fmt.Errorf("store.set: value is not JSON-serializable: %w", err)
			}
			return nil, e.store.Set(k, json.RawMessage(s))
		}),
		"delete": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			k, err := argStr(info, 0, "key")
			if err != nil {
				return nil, err
			}
			return nil, e.store.Delete(k)
		}),
		"keys": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			return e.toJS(e.store.Keys())
		}),
	}))

	// ---- sleep(ms): blocks; doesn't count toward the JS time limit
	g.Set("sleep", e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		ms := int64(0)
		if a := arg(info, 0); a != nil && a.IsNumber() {
			ms = a.Integer()
		}
		d := time.Duration(ms) * time.Millisecond
		if d > maxSleep {
			return nil, fmt.Errorf("sleep: max is %s", maxSleep)
		}
		time.Sleep(d)
		return nil, nil
	}))

	// ---- exec(cmd, {timeout, cwd, background}?): runs cmd with bash -c in the
	// workspace; returns {code, stdout, stderr}. A nonzero exit is not an
	// error. With background it starts a job and returns {id, pid} (jobs.go).
	g.Set("exec", e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		cmdStr, err := argStr(info, 0, "cmd")
		if err != nil {
			return nil, err
		}
		if !e.grants.covers(shellGrant) {
			if why := checkShell(cmdStr); why != "" {
				return nil, errors.New(why)
			}
		}
		timeout := maxSleep
		dir := e.rootReal()
		background := false
		if a := arg(info, 1); a != nil && a.IsObject() {
			o := a.Object()
			if t, _ := o.Get("timeout"); t != nil && t.IsNumber() {
				timeout = time.Duration(t.Integer()) * time.Millisecond
				if timeout <= 0 || timeout > 10*time.Minute {
					return nil, errors.New("exec: timeout must be 1ms..10min")
				}
			}
			if c, _ := o.Get("cwd"); c != nil && c.IsString() && c.String() != "" {
				p, err := e.safePath(c.String())
				if err != nil {
					return nil, err
				}
				dir = p
			}
			if b, _ := o.Get("background"); b != nil && b.Boolean() {
				background = true
			}
		}
		if background {
			j, err := e.jobs.start(cmdStr, dir)
			if err != nil {
				return nil, err
			}
			return e.toJS(map[string]any{"id": j.id, "pid": j.cmd.Process.Pid})
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "bash", "-c", cmdStr)
		cmd.Dir = dir
		var so, se bytes.Buffer
		cmd.Stdout, cmd.Stderr = &so, &se
		runErr := cmd.Run()
		code := 0
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("exec: timed out after %s", timeout)
		}
		if runErr != nil {
			var ee *exec.ExitError
			if !errors.As(runErr, &ee) {
				return nil, fmt.Errorf("exec: %v", runErr)
			}
			code = ee.ExitCode()
		}
		clip := func(b []byte) string {
			if len(b) > maxBody {
				return string(b[:maxBody]) + "\n…[clipped]"
			}
			return string(b)
		}
		return e.toJS(map[string]any{"code": code, "stdout": clip(so.Bytes()), "stderr": clip(se.Bytes())})
	}))

	// ---- exec.request(why): asks the human to allow shell file tools in
	// exec (shellguard.go); like fs.request, "always" persists in grants.json
	g.Set("__execRequest", e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		why := ""
		if a := arg(info, 0); a != nil && !a.IsUndefined() {
			why = a.String()
		}
		ok, err := e.requestShell(why)
		if err != nil {
			return nil, err
		}
		return v8.NewValue(e.iso, ok)
	}))
	if _, err := e.ctx.RunScript(`exec.request = __execRequest; delete globalThis.__execRequest;`, "exec.js"); err != nil {
		panic(err)
	}

	// ---- later(question, why?): saves a question for the human to answer at
	// a calm moment, instead of interrupting now
	g.Set("later", e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		q, err := argStr(info, 0, "question")
		if err != nil {
			return nil, err
		}
		why := ""
		if a := arg(info, 1); a != nil && !a.IsUndefined() {
			why = a.String()
		}
		if e.cfg.QRoot == "" {
			return v8.NewValue(e.iso, "not saved: no question book here")
		}
		return v8.NewValue(e.iso, queueQuestion(e.cfg.QRoot, "task", q, why))
	}))

	// ---- ask(question, options?, {multi, header}?): asks the human and
	// returns their answer (see ask.go for the shapes)
	g.Set("ask", e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		q, err := argStr(info, 0, "question")
		if err != nil {
			return nil, err
		}
		req := AskReq{Question: q}
		var raw []any
		if err := e.fromJS(arg(info, 1), &raw); err != nil {
			return nil, errors.New("ask: options must be an array of strings or {label, description}")
		}
		if req.Options, err = parseAskOptions(raw); err != nil {
			return nil, err
		}
		var opts struct {
			Multi  bool   `json:"multi"`
			Header string `json:"header"`
		}
		if err := e.fromJS(arg(info, 2), &opts); err != nil {
			return nil, errors.New("ask: the third argument must be {multi, header}")
		}
		req.Multi, req.Header = opts.Multi && len(req.Options) > 0, opts.Header
		e.asked = true
		if e.cfg.Ask != nil {
			r, ok := e.cfg.Ask(req)
			if !ok {
				return nil, errors.New("ask: nobody answered (the host went away)")
			}
			return e.toJS(askResult(req, r))
		}
		if e.cfg.Chat {
			return nil, errors.New("ask: the human is on a chat and can't answer mid-task; end the task with your question (done() or finish()); the reply arrives as the next message")
		}
		if e.cfg.Offline {
			saved := "not saved"
			if e.cfg.QRoot != "" {
				saved = queueQuestion(e.cfg.QRoot, "replay", q, "")
			}
			return nil, fmt.Errorf("ask: the human isn't here (%s); continue without the answer", saved)
		}
		fmt.Printf("\x1b[1;36m? %s\x1b[0m\n» ", terminalPrompt(req))
		line, ok := e.readLine()
		if !ok {
			return nil, errors.New("ask: no input available (stdin closed)")
		}
		return e.toJS(askResult(req, parseTerminalReply(req, line)))
	}))
}

// ------------------------------------------------------------- fs sandbox

func (e *Engine) pathArg(info *v8.FunctionCallbackInfo) (string, error) {
	p, err := argStr(info, 0, "path")
	if err != nil {
		return "", err
	}
	return e.safePath(p)
}

// safePath maps a JS path onto cfg.Root and refuses anything that escapes
// it, symlinks included.
func (e *Engine) safePath(p string) (string, error) {
	if isHostPath(p) {
		return e.grantedPath(p)
	}
	root, err := filepath.EvalSymlinks(e.cfg.Root)
	if err != nil {
		return "", err
	}
	full := filepath.Join(root, filepath.Clean("/"+p))

	// Resolve symlinks on the longest existing prefix.
	probe, rest := full, ""
	for {
		if real, err := filepath.EvalSymlinks(probe); err == nil {
			full = filepath.Join(real, rest)
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		rest = filepath.Join(filepath.Base(probe), rest)
		probe = parent
	}
	if full != root && !strings.HasPrefix(full, root+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes the workspace: %s", p)
	}
	// The project's dream folder (lessons, tests, journal) is off limits to
	// task code, so a task can't read the checks or rewrite its own rules.
	if rel, _ := filepath.Rel(root, full); rel == dreamDirName || strings.HasPrefix(rel, dreamDirName+string(filepath.Separator)) {
		return "", fmt.Errorf("no such file: %s", p)
	}
	return full, nil
}

func (e *Engine) rootReal() string {
	r, err := filepath.EvalSymlinks(e.cfg.Root)
	if err != nil {
		return e.cfg.Root
	}
	return r
}

// fsErr strips the absolute host path from errors shown to JS.
func (e *Engine) fsErr(err error) error {
	if err == nil {
		return nil
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		root, _ := filepath.EvalSymlinks(e.cfg.Root)
		rel, _ := filepath.Rel(root, pe.Path)
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			rel = pe.Path // a granted folder; the agent named it itself
		}
		return fmt.Errorf("%s %s: %v", pe.Op, rel, pe.Err)
	}
	return err
}

// ------------------------------------------------------------------ store

type Store struct {
	mu   sync.Mutex
	path string
	data map[string]json.RawMessage
}

func OpenStore(path string) (*Store, error) {
	s := &Store{path: path, data: map[string]json.RawMessage{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &s.data); err != nil {
			return nil, fmt.Errorf("store %s: %w", path, err)
		}
	}
	return s, nil
}

func (s *Store) Get(k string) (json.RawMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[k]
	return v, ok
}

func (s *Store) Set(k string, v json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[k] = v
	return s.save()
}

func (s *Store) Delete(k string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, k)
	return s.save()
}

func (s *Store) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ks := make([]string, 0, len(s.data))
	for k := range s.data {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// save writes atomically: temp file + rename.
func (s *Store) save() error {
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

type fetchOpts struct {
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

var fetchClient = &http.Client{Timeout: 30 * time.Second}

// doFetch is one HTTP request; pure Go, safe off the engine's goroutine.
func doFetch(url string, o fetchOpts) (map[string]any, error) {
	if o.Method == "" {
		o.Method = "GET"
	}
	var body io.Reader
	if o.Body != "" {
		body = strings.NewReader(o.Body)
	}
	req, err := http.NewRequest(strings.ToUpper(o.Method), url, body)
	if err != nil {
		return nil, err
	}
	for k, v := range o.Headers {
		req.Header.Set(k, v)
	}
	resp, err := fetchClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, err
	}
	hdr := map[string]string{}
	for k := range resp.Header {
		hdr[strings.ToLower(k)] = resp.Header.Get(k)
	}
	return map[string]any{"status": resp.StatusCode, "headers": hdr, "body": string(b)}, nil
}

// argOr is argument i as a string, or "" if absent (for messages).
func argOr(info *v8.FunctionCallbackInfo, i int) string {
	if a := arg(info, i); a != nil && !a.IsUndefined() {
		return a.String()
	}
	return ""
}
