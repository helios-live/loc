package main

import (
	"path/filepath"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	v8 "github.com/tommie/v8go"
)

// Engine owns one V8 isolate + context that lives for the whole process.
type Engine struct {
	iso   *v8.Isolate
	ctx   *v8.Context
	cfg   Config
	logs  []string
	done  *string
	asked bool // ask() was called during the current task

	Out io.Writer // where term.* writes (stdout; discarded in dreams)

	stop chan struct{} // ends the watchdog goroutine

	readLine func() (string, bool) // shared with the REPL, used by ask()
	grants   *grants               // folders outside Root the human allowed
	store    *Store

	// setTimeout queue
	timers  map[int]*timer
	nextTID int

	// async host work (fetch): each runs in a goroutine; its result comes
	// back on results and settles the promise on the engine's goroutine.
	pending map[int]*v8.PromiseResolver
	results chan asyncResult
	nextAID int
	slots   chan struct{} // caps work in flight

	wd watchdog

	jobs *jobTable // background exec jobs (jobs.go)
}

type Config struct {
	Timeout time.Duration // JS CPU time per script (host calls don't count)
	MaxWait time.Duration // max wall time spent waiting on timers per script
	Root    string        // folder fs.* is confined to
	Store   string        // JSON file backing store.*

	// Offline: no human is there (a dream run). ask() doesn't print or wait;
	// it saves the question for later and throws.
	Offline bool
	// QRoot is the project whose question book later() and offline ask()
	// write to; empty means questions aren't saved.
	QRoot string

	// VCS installs git() and gitea().
	VCS bool
	// Chat: the human is on a chat, not at this terminal (serve mode). ask()
	// can't wait for a reply there; it throws and says to finish with done().
	Chat bool
	// Approve, if set, asks the human to grant a path (engine mode with
	// -approve: the host GUI answers). Returns "always", "once" or "".
	Approve Approver
	// Ask, if set, shows ask() questions in the host GUI (engine mode with
	// -approve) instead of failing as Chat would.
	Ask Asker
	// OnJob, if set, is told when a background job ends and no script saw
	// it end (engine mode: an {"event":...} line). It runs on a job's
	// goroutine, not the engine's.
	OnJob func(JobEvent)
	// OnJobState, if set, hears every job start and end, whether seen or
	// not, for a host UI listing jobs (engine mode: job_state events).
	OnJobState func(JobEvent)
}

type timer struct {
	id  int
	due time.Time
	fn  *v8.Function
}

// watchdog terminates a script once it has used cfg.Timeout of JS time.
// Time spent inside Go host functions (fetch, sleep, ask, …) is not counted.
type watchdog struct {
	mu      sync.Mutex
	running bool
	inHost  int
	used    time.Duration
	since   time.Time
}

func NewEngine(cfg Config, readLine func() (string, bool)) (*Engine, error) {
	// An absolute root: safePath compares paths against it, and a relative
	// one like "." never prefixes the joined paths ("./x" vs "x").
	if cfg.Root != "" {
		abs, err := filepath.Abs(cfg.Root)
		if err != nil {
			return nil, err
		}
		cfg.Root = abs
	}
	st, err := OpenStore(cfg.Store)
	if err != nil {
		return nil, err
	}
	e := &Engine{
		iso:      v8.NewIsolate(),
		cfg:      cfg,
		readLine: readLine,
		grants:   loadGrants(cfg.Root),
		store:    st,
		timers:   map[int]*timer{},
		pending:  map[int]*v8.PromiseResolver{},
		results:  make(chan asyncResult, 64),
		slots:    make(chan struct{}, 32),
		stop:     make(chan struct{}),
		jobs:     newJobTable(cfg.OnJob, cfg.OnJobState),
	}
	e.ctx = v8.NewContext(e.iso)
	e.installCore()
	e.installHost()
	e.installTerm()
	e.installJobs()
	if cfg.VCS {
		e.installVCS()
	}
	go e.watch()
	return e, nil
}

// ------------------------------------------------------------- helpers

// fn wraps a Go callback as a JS function; a returned error is thrown as a
// real JS Error (so e.message works).
func (e *Engine) fn(cb v8.FunctionCallbackWithError) *v8.Function {
	return v8.NewFunctionTemplate(e.iso, func(info *v8.FunctionCallbackInfo) *v8.Value {
		v, err := cb(info)
		if err == nil {
			return v
		}
		msg, _ := v8.NewValue(e.iso, err.Error())
		ctor, _ := e.ctx.Global().Get("Error")
		if f, ferr := ctor.AsFunction(); ferr == nil {
			if ev, cerr := f.Call(v8.Undefined(e.iso), msg); cerr == nil {
				return e.iso.ThrowException(ev)
			}
		}
		return e.iso.ThrowException(msg)
	}).GetFunction(e.ctx)
}

// host wraps a callback that may block (I/O, sleeping, waiting on the user):
// the watchdog clock is paused while it runs.
func (e *Engine) host(cb v8.FunctionCallbackWithError) *v8.Function {
	return e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		e.enterHost()
		defer e.exitHost()
		return cb(info)
	})
}

func (e *Engine) object(methods map[string]*v8.Function) *v8.Object {
	o, _ := v8.NewObjectTemplate(e.iso).NewInstance(e.ctx)
	for k, f := range methods {
		o.Set(k, f)
	}
	return o
}

// toJS converts any JSON-able Go value into a JS value.
func (e *Engine) toJS(v any) (*v8.Value, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return v8.JSONParse(e.ctx, string(b))
}

// fromJS decodes a JS value into a Go value through JSON.
func (e *Engine) fromJS(v *v8.Value, out any) error {
	if v == nil || v.IsUndefined() || v.IsNull() {
		return nil
	}
	s, err := v8.JSONStringify(e.ctx, v)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(s), out)
}

func arg(info *v8.FunctionCallbackInfo, i int) *v8.Value {
	if a := info.Args(); i < len(a) {
		return a[i]
	}
	return nil
}

func argStr(info *v8.FunctionCallbackInfo, i int, name string) (string, error) {
	a := arg(info, i)
	if a == nil || a.IsUndefined() || a.IsNull() {
		return "", fmt.Errorf("missing argument: %s", name)
	}
	return a.String(), nil
}

// show renders a value: strings raw, everything else as JSON when possible.
func (e *Engine) show(v *v8.Value) string {
	if v == nil || v.IsUndefined() {
		return "undefined"
	}
	if v.IsString() || v.IsFunction() || v.IsNativeError() {
		return v.String()
	}
	if j, err := v8.JSONStringify(e.ctx, v); err == nil && j != "" {
		return j
	}
	return v.String()
}

// ------------------------------------------------------------ core globals

func (e *Engine) installCore() {
	g := e.ctx.Global()

	g.Set("console", e.object(map[string]*v8.Function{
		"log": e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			parts := make([]string, 0, len(info.Args()))
			for _, a := range info.Args() {
				parts = append(parts, e.show(a))
			}
			e.logs = append(e.logs, strings.Join(parts, " "))
			return nil, nil
		}),
	}))

	done := e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		s := ""
		if a := arg(info, 0); a != nil {
			s = e.show(a)
		}
		e.done = &s
		return nil, nil
	})
	g.Set("done", done)
	g.Set("finish", done) // the tool mode name: ends the task from inside a script

	g.Set("setTimeout", e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		a := arg(info, 0)
		if a == nil || !a.IsFunction() {
			return nil, fmt.Errorf("setTimeout: first argument must be a function")
		}
		f, _ := a.AsFunction()
		ms := int64(0)
		if d := arg(info, 1); d != nil && d.IsNumber() {
			ms = d.Integer()
		}
		e.nextTID++
		e.timers[e.nextTID] = &timer{id: e.nextTID, due: time.Now().Add(time.Duration(ms) * time.Millisecond), fn: f}
		return v8.NewValue(e.iso, int32(e.nextTID))
	}))

	g.Set("clearTimeout", e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
		if a := arg(info, 0); a != nil && a.IsNumber() {
			delete(e.timers, int(a.Integer()))
		}
		return nil, nil
	}))
}

// ---------------------------------------------------------------- watchdog

// Close stops the watchdog and frees the isolate.
func (e *Engine) Close() {
	e.jobs.killAll()
	e.jobs.cleanup()
	close(e.stop)
	e.ctx.Close()
	e.iso.Dispose()
}

func (e *Engine) watch() {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-e.stop:
			return
		case <-t.C:
		}
		e.wd.mu.Lock()
		over := e.wd.running && e.wd.inHost == 0 && e.wd.used+time.Since(e.wd.since) > e.cfg.Timeout
		if over {
			e.wd.running = false
		}
		e.wd.mu.Unlock()
		if over {
			e.iso.TerminateExecution()
		}
	}
}

func (e *Engine) startClock() {
	e.wd.mu.Lock()
	e.wd.running, e.wd.inHost, e.wd.used, e.wd.since = true, 0, 0, time.Now()
	e.wd.mu.Unlock()
}

func (e *Engine) stopClock() {
	e.wd.mu.Lock()
	e.wd.running = false
	e.wd.mu.Unlock()
}

func (e *Engine) enterHost() {
	e.wd.mu.Lock()
	if e.wd.inHost == 0 {
		e.wd.used += time.Since(e.wd.since)
	}
	e.wd.inHost++
	e.wd.mu.Unlock()
}

func (e *Engine) exitHost() {
	e.wd.mu.Lock()
	e.wd.inHost--
	if e.wd.inHost == 0 {
		e.wd.since = time.Now()
	}
	e.wd.mu.Unlock()
}

// -------------------------------------------------------------------- run

// Run executes one script, then drives its event loop: microtasks, pending
// promises and setTimeout callbacks, until everything settles.
func (e *Engine) Run(src string) (string, error) {
	e.logs = nil
	e.jobs.begin()
	defer e.jobs.end()
	e.startClock()
	defer e.stopClock()

	val, err := e.ctx.RunScript(src, "claude.js")
	if err != nil {
		e.dropPending()
		err = jsErr(err)
		if strings.Contains(err.Error(), "await is only valid") {
			err = fmt.Errorf("%w\n(top-level await isn't available: end the script with a promise, e.g. (async () => { ... })() or fetch(u).then(...))", err)
		}
		return "", err
	}

	var p *v8.Promise
	if val != nil && val.IsPromise() {
		p, _ = val.AsPromise()
	}

	// Wait like Node does: until no timer and no async work is left.
	deadline := time.Now().Add(e.cfg.MaxWait)
	for {
		e.ctx.PerformMicrotaskCheckpoint()
		if len(e.timers) == 0 && len(e.pending) == 0 {
			break
		}
		// Timers may wait at most MaxWait; async work (fetch, git, gitea)
		// is bounded by its own timeouts instead, so a slow push isn't cut.
		var t *timer
		var tick <-chan time.Time
		if len(e.timers) > 0 {
			t = e.nextTimer()
			if !t.due.After(deadline) {
				tick = time.After(time.Until(t.due))
			} else if len(e.pending) == 0 {
				e.dropPending()
				return "", fmt.Errorf("timers still pending after waiting %s; dropped them", e.cfg.MaxWait)
			}
		}
		e.enterHost()
		select {
		case r := <-e.results:
			e.exitHost()
			e.settle(r)
		case <-tick:
			e.exitHost()
			delete(e.timers, t.id)
			if _, err := t.fn.Call(v8.Undefined(e.iso)); err != nil {
				e.dropPending()
				return "", jsErr(err)
			}
		}
	}

	if p != nil {
		switch p.State() {
		case v8.Rejected:
			return "", fmt.Errorf("promise rejected: %s", e.show(p.Result()))
		case v8.Pending:
			return "", fmt.Errorf("promise never settled (nothing left to wait on)")
		}
		val = p.Result()
	}
	return e.show(val), nil
}

type asyncResult struct {
	id  int
	val any
	err error
}

// async runs work in a goroutine and returns a promise for its result.
// work must not touch V8.
func (e *Engine) async(work func() (any, error)) (*v8.Value, error) {
	res, err := v8.NewPromiseResolver(e.ctx)
	if err != nil {
		return nil, err
	}
	e.nextAID++
	id := e.nextAID
	e.pending[id] = res
	go func() {
		e.slots <- struct{}{}
		v, err := work()
		<-e.slots
		e.results <- asyncResult{id, v, err}
	}()
	return res.GetPromise().Value, nil
}

// settle resolves or rejects the promise a result belongs to; results of
// work dropped by an earlier script are ignored.
func (e *Engine) settle(r asyncResult) {
	res, ok := e.pending[r.id]
	if !ok {
		return
	}
	delete(e.pending, r.id)
	if r.err != nil {
		res.Reject(e.newError(r.err.Error()))
		return
	}
	v, err := e.toJS(r.val)
	if err != nil {
		res.Reject(e.newError(err.Error()))
		return
	}
	res.Resolve(v)
}

// dropPending forgets timers and async work when a script ends early.
func (e *Engine) dropPending() {
	e.timers = map[int]*timer{}
	e.pending = map[int]*v8.PromiseResolver{}
}

// newError is a real JS Error with this message.
func (e *Engine) newError(msg string) *v8.Value {
	m, _ := v8.NewValue(e.iso, msg)
	ctor, _ := e.ctx.Global().Get("Error")
	if f, err := ctor.AsFunction(); err == nil {
		if ev, err := f.Call(v8.Undefined(e.iso), m); err == nil {
			return ev
		}
	}
	return m
}

func (e *Engine) nextTimer() *timer {
	ts := make([]*timer, 0, len(e.timers))
	for _, t := range e.timers {
		ts = append(ts, t)
	}
	sort.Slice(ts, func(i, j int) bool {
		if ts[i].due.Equal(ts[j].due) {
			return ts[i].id < ts[j].id
		}
		return ts[i].due.Before(ts[j].due)
	})
	return ts[0]
}

func jsErr(err error) error {
	if je, ok := err.(*v8.JSError); ok && je.StackTrace != "" {
		return fmt.Errorf("%s", je.StackTrace)
	}
	return err
}
