package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	v8 "github.com/tommie/v8go"
)

// Background jobs: exec(cmd, {background: true}) starts cmd and returns at
// once; the job outlives the script (servers, watchers, long builds) and is
// checked with jobs.list/output/wait/kill. Output (stdout and stderr
// interleaved) is kept in memory, the newest maxJobBuf bytes.
//
// Wake-ups: when a job ends and no script saw it end, the host is told
// (Config.OnJob; engine mode sends an {"event":...} line), so the model can
// start a job, carry on, and hear about it without polling. A job that ends
// while a script runs is held until the script ends, and dropped if the
// script saw it end (jobs.wait/output/list/kill): the model already knows.

const (
	maxJobLog  = 16 << 20 // a job's log file stops growing here
	maxJobBuf  = 4 << 20
	maxJobWait = 10 * time.Minute
	jobTailLen = 2000
)

// JobEvent is what a host is told when a job ends unseen.
type JobEvent struct {
	ID      int     `json:"id"`
	Cmd     string  `json:"cmd"`
	State   string  `json:"state"` // exited | killed
	Code    int     `json:"code"`
	Seconds float64 `json:"seconds"`
	Tail    string  `json:"tail"` // the end of its output
	Pid     int     `json:"pid"`  // also its process group
	Log     string  `json:"log"`  // file with its output, for a host UI
}

type bgJob struct {
	id      int
	cmdStr  string
	cmd     *exec.Cmd
	started time.Time
	done    chan struct{}
	log     *os.File // its output, tee'd for a host UI (nil if unavailable)
	logPath string
	logged  int

	// guarded by jobTable.mu
	ended    time.Time
	buf      []byte
	base     int // bytes dropped from the front of buf
	read     int // absolute offset the model has read up to
	exited   bool
	killed   bool
	code     int
	seen     bool // a script saw it end
	notified bool // the host was told it ended
}

type jobTable struct {
	mu     sync.Mutex
	m      map[int]*bgJob
	next   int
	busy   bool  // a script is running
	newIDs []int // jobs the running script started
	notify func(JobEvent)
	// state, if set, hears every start and end (for a host UI listing jobs).
	state  func(JobEvent)
	logDir string
}

func newJobTable(notify, state func(JobEvent)) *jobTable {
	return &jobTable{m: map[int]*bgJob{}, notify: notify, state: state}
}

type jobWriter struct {
	t *jobTable
	j *bgJob
}

func (w jobWriter) Write(p []byte) (int, error) {
	w.t.mu.Lock()
	defer w.t.mu.Unlock()
	j := w.j
	j.buf = append(j.buf, p...)
	if j.log != nil && j.logged < maxJobLog {
		n, _ := j.log.Write(p)
		j.logged += n
		if j.logged >= maxJobLog {
			j.log.WriteString("\n…[log capped]\n")
		}
	}
	if over := len(j.buf) - maxJobBuf; over > 0 {
		j.buf = append([]byte(nil), j.buf[over:]...)
		j.base += over
	}
	return len(p), nil
}

func (t *jobTable) start(cmdStr, dir string) (*bgJob, error) {
	cmd := exec.Command("bash", "-c", cmdStr)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so kill reaches its children
	t.mu.Lock()
	t.next++
	j := &bgJob{id: t.next, cmdStr: cmdStr, cmd: cmd, done: make(chan struct{})}
	if t.state != nil {
		if t.logDir == "" {
			t.logDir, _ = os.MkdirTemp("", "loc-jobs-")
		}
		if t.logDir != "" {
			j.logPath = filepath.Join(t.logDir, fmt.Sprintf("%d.log", j.id))
			j.log, _ = os.Create(j.logPath)
		}
	}
	t.mu.Unlock()
	w := jobWriter{t, j}
	cmd.Stdout, cmd.Stderr = w, w
	j.started = time.Now()
	if err := cmd.Start(); err != nil {
		if j.log != nil {
			j.log.Close()
			os.Remove(j.logPath)
		}
		return nil, fmt.Errorf("exec: %v", err)
	}
	t.mu.Lock()
	t.m[j.id] = j
	t.newIDs = append(t.newIDs, j.id)
	startEv := j.event()
	t.mu.Unlock()
	if t.state != nil {
		t.state(startEv)
	}
	go func() {
		err := cmd.Wait()
		code, signaled := 0, false
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
				if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					signaled = true // stopped from outside (a host UI) or by kill
				}
			} else {
				code = -1
			}
		}
		t.mu.Lock()
		j.exited, j.code, j.ended = true, code, time.Now()
		if signaled {
			j.killed = true
		}
		if j.log != nil {
			j.log.Close()
		}
		endEv := j.event()
		var ev *JobEvent
		if !t.busy && !j.seen && !j.notified && t.notify != nil {
			j.notified = true
			e := j.event()
			ev = &e
		}
		t.mu.Unlock()
		close(j.done)
		if t.state != nil {
			t.state(endEv)
		}
		if ev != nil {
			t.notify(*ev)
		}
	}()
	return j, nil
}

func (t *jobTable) get(id int) (*bgJob, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	j := t.m[id]
	if j == nil {
		return nil, fmt.Errorf("jobs: no job %d", id)
	}
	return j, nil
}

// begin and end bracket a script; end tells the host about jobs that ended
// meanwhile and that the script didn't see end.
func (t *jobTable) begin() {
	t.mu.Lock()
	t.busy = true
	t.newIDs = nil
	t.mu.Unlock()
}

// started lists the jobs the last script started.
func (t *jobTable) started() []int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]int(nil), t.newIDs...)
}

func (t *jobTable) end() {
	t.mu.Lock()
	t.busy = false
	var evs []JobEvent
	if t.notify != nil {
		for _, j := range t.sorted() {
			if j.exited && !j.seen && !j.notified {
				j.notified = true
				evs = append(evs, j.event())
			}
		}
	}
	t.mu.Unlock()
	for _, ev := range evs {
		t.notify(ev)
	}
}

func (t *jobTable) sorted() []*bgJob { // under mu
	js := make([]*bgJob, 0, len(t.m))
	for _, j := range t.m {
		js = append(js, j)
	}
	sort.Slice(js, func(a, b int) bool { return js[a].id < js[b].id })
	return js
}

// The bgJob methods below are called under jobTable.mu.

func (j *bgJob) state() string {
	switch {
	case !j.exited:
		return "running"
	case j.killed:
		return "killed"
	}
	return "exited"
}

func (j *bgJob) seconds() float64 {
	end := j.ended
	if !j.exited {
		end = time.Now()
	}
	return float64(end.Sub(j.started).Milliseconds()) / 1000
}

func (j *bgJob) event() JobEvent {
	tail := j.buf
	if len(tail) > jobTailLen {
		tail = tail[len(tail)-jobTailLen:]
	}
	pid := 0
	if j.cmd.Process != nil {
		pid = j.cmd.Process.Pid
	}
	return JobEvent{ID: j.id, Cmd: j.cmdStr, State: j.state(), Code: j.code, Seconds: j.seconds(), Tail: string(tail), Pid: pid, Log: j.logPath}
}

func (j *bgJob) info() map[string]any {
	m := map[string]any{"id": j.id, "cmd": j.cmdStr, "state": j.state(), "seconds": j.seconds()}
	if j.exited {
		m["code"] = j.code
	}
	return m
}

// output reports the job with its output since the last check (with all:
// everything still kept); a job seen ended counts as seen.
func (t *jobTable) output(j *bgJob, all bool) map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	from := j.read
	if all {
		from = 0
	}
	out := ""
	if from < j.base {
		out = fmt.Sprintf("…[%d bytes dropped]\n", j.base-from)
		from = j.base
	}
	out += string(j.buf[from-j.base:])
	j.read = j.base + len(j.buf)
	if j.exited {
		j.seen = true
	}
	m := j.info()
	m["output"] = out
	return m
}

// kill stops a running job and its children (TERM, then KILL after 2s);
// false if it had already ended.
func (t *jobTable) kill(j *bgJob) bool {
	t.mu.Lock()
	if j.exited {
		j.seen = true
		t.mu.Unlock()
		return false
	}
	j.killed, j.seen = true, true
	t.mu.Unlock()
	pid := j.cmd.Process.Pid
	syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-j.done:
	case <-time.After(2 * time.Second):
		syscall.Kill(-pid, syscall.SIGKILL)
		<-j.done
	}
	return true
}

// killAll stops every running job (the context is going away).
func (t *jobTable) killAll() {
	t.mu.Lock()
	var run []*bgJob
	for _, j := range t.m {
		if !j.exited {
			run = append(run, j)
		}
	}
	t.mu.Unlock()
	var wg sync.WaitGroup
	for _, j := range run {
		wg.Add(1)
		go func() { defer wg.Done(); t.kill(j) }()
	}
	wg.Wait()
}

// cleanup removes the jobs' log files (the context is gone).
func (t *jobTable) cleanup() {
	t.mu.Lock()
	dir := t.logDir
	t.mu.Unlock()
	if dir != "" {
		os.RemoveAll(dir)
	}
}

func jobID(info *v8.FunctionCallbackInfo) (int, error) {
	a := arg(info, 0)
	if a == nil || !a.IsNumber() {
		return 0, errors.New("jobs: the first argument must be a job id (a number)")
	}
	return int(a.Integer()), nil
}

func (e *Engine) installJobs() {
	e.ctx.Global().Set("jobs", e.object(map[string]*v8.Function{
		"list": e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			e.jobs.mu.Lock()
			out := []map[string]any{}
			for _, j := range e.jobs.sorted() {
				if j.exited {
					j.seen = true
				}
				out = append(out, j.info())
			}
			e.jobs.mu.Unlock()
			return e.toJS(out)
		}),
		"output": e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			id, err := jobID(info)
			if err != nil {
				return nil, err
			}
			j, err := e.jobs.get(id)
			if err != nil {
				return nil, err
			}
			var o struct {
				All bool `json:"all"`
			}
			if err := e.fromJS(arg(info, 1), &o); err != nil {
				return nil, errors.New("jobs.output: the second argument must be {all}")
			}
			return e.toJS(e.jobs.output(j, o.All))
		}),
		"wait": e.fn(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			id, err := jobID(info)
			if err != nil {
				return nil, err
			}
			j, err := e.jobs.get(id)
			if err != nil {
				return nil, err
			}
			d := maxJobWait
			if a := arg(info, 1); a != nil && a.IsNumber() {
				d = time.Duration(a.Integer()) * time.Millisecond
				if d <= 0 || d > maxJobWait {
					return nil, fmt.Errorf("jobs.wait: ms must be 1..%d", maxJobWait.Milliseconds())
				}
			}
			return e.async(func() (any, error) {
				select {
				case <-j.done:
				case <-time.After(d):
				}
				return e.jobs.output(j, false), nil
			})
		}),
		"kill": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			id, err := jobID(info)
			if err != nil {
				return nil, err
			}
			j, err := e.jobs.get(id)
			if err != nil {
				return nil, err
			}
			return v8.NewValue(e.iso, e.jobs.kill(j))
		}),
	}))
}
