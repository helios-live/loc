package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The benchmark: the same tasks, each in a fresh sandbox, run by three arms
// on the same model, then checked by the task's own JS check.
//
//   cc    plain Claude Code (`claude -p`, its default tools, no user settings)
//   loc   this harness: replies are JS in a persistent V8 context
//   bash  this harness with bash instead of V8 (bash.go)
//
// Tasks live in <dir>/tasks/*.json (written by <dir>/gen.py); results and an
// HTML report go to <dir>/results/.

type BenchOpts struct {
	Dir   string
	Arms  []string
	Model string
	Steps int
	Reps  int
	Par   int
	UI    *UI
	Stamp string // results/<Stamp>.* and results/<Stamp>/ (run transcripts)
	// Trusted is a folder Claude Code already trusts; cc-code runs its
	// sandboxes inside it (an interactive session asks about trust
	// otherwise, and subfolders of a trusted folder are trusted).
	Trusted string
}

type BenchRun struct {
	Task     string  `json:"task"`
	Arm      string  `json:"arm"`
	Rep      int     `json:"rep"`
	Pass     bool    `json:"pass"`
	Finished bool    `json:"finished"`
	Turns    int     `json:"turns"`
	Cost     float64 `json:"cost_usd"`
	Tokens   int     `json:"tokens"`
	Seconds  float64 `json:"seconds"`
	Answer   string  `json:"answer,omitempty"`
	// Tools counts tool calls by name; Batch is the most calls the model
	// made in one message (parallel calls). Subagents shows as Task/Agent.
	Tools map[string]int `json:"tools,omitempty"`
	Batch int            `json:"batch,omitempty"`
	Note  string         `json:"note,omitempty"`
}

type BenchReport struct {
	Time  string     `json:"time"`
	Model string     `json:"model"`
	Steps int        `json:"steps"`
	Reps  int        `json:"reps"`
	Arms  []string   `json:"arms"`
	Tasks []string   `json:"tasks"`
	Runs  []BenchRun `json:"runs"`
}

const benchRunTimeout = 20 * time.Minute

func runBench(o BenchOpts) error {
	tests := loadBenchTasks(o.Dir)
	if len(tests) == 0 {
		return fmt.Errorf("no tasks in %s/tasks", o.Dir)
	}
	for _, a := range o.Arms {
		switch a {
		case "cc", "loc", "bash", "loc-tool", "bash-tool":
		case "cc-code":
			if o.Trusted == "" {
				return fmt.Errorf("arm cc-code needs -trusted <folder Claude Code trusts>")
			}
			if _, err := exec.LookPath("tmux"); err != nil {
				return fmt.Errorf("arm cc-code needs tmux")
			}
		default:
			return fmt.Errorf("unknown arm %q (cc, cc-code, loc, bash, loc-tool, bash-tool)", a)
		}
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	base, stopServer, err := benchServer()
	if err != nil {
		return err
	}
	defer stopServer()
	for i := range tests {
		tests[i] = withBase(tests[i], base)
	}
	reps := max(1, o.Reps)
	o.Stamp = time.Now().Format("20060102-150405")
	rep := BenchReport{Time: time.Now().Format(time.RFC3339), Model: orDefault(o.Model), Steps: o.Steps, Reps: reps, Arms: o.Arms}
	for _, t := range tests {
		rep.Tasks = append(rep.Tasks, t.Name)
	}

	type job struct {
		t   Test
		arm string
		rep int
	}
	var jobs []job
	// Interleave arms so a slow stretch of the day hits all of them alike.
	for k := 1; k <= reps; k++ {
		for _, t := range tests {
			for _, a := range o.Arms {
				jobs = append(jobs, job{t, a, k})
			}
		}
	}
	fmt.Printf("bench: %d tasks × %d arms × %d reps = %d runs, %d at once\n", len(tests), len(o.Arms), reps, len(jobs), max(1, o.Par))

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(1, o.Par))
	done := 0
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := benchOne(o, self, j.t, j.arm, j.rep)
			r.Rep = j.rep
			mu.Lock()
			defer mu.Unlock()
			rep.Runs = append(rep.Runs, r)
			done++
			mark := o.UI.paint(cGreen, "✔")
			if !r.Pass {
				mark = o.UI.paint(cRed, "✘")
			}
			note := ""
			if len(r.Tools) > 0 {
				note = o.UI.paint(cGray, fmt.Sprintf(" · max %d at once · %s", r.Batch, toolList(r.Tools)))
			}
			if r.Note != "" {
				note += o.UI.paint(cGray, " · "+firstLine(r.Note))
			}
			fmt.Printf("%s %-14s %-9s #%d  %2d turns  $%.3f  %4.0fs  [%d/%d]%s\n",
				mark, r.Task, r.Arm, r.Rep, r.Turns, r.Cost, r.Seconds, done, len(jobs), note)
		}(j)
	}
	wg.Wait()
	sort.Slice(rep.Runs, func(a, b int) bool {
		x, y := rep.Runs[a], rep.Runs[b]
		if x.Task != y.Task {
			return x.Task < y.Task
		}
		if x.Arm != y.Arm {
			return x.Arm < y.Arm
		}
		return x.Rep < y.Rep
	})

	out := filepath.Join(o.Dir, "results")
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	stamp := o.Stamp
	b, _ := json.MarshalIndent(rep, "", "  ")
	if err := os.WriteFile(filepath.Join(out, stamp+".json"), b, 0o644); err != nil {
		return err
	}
	page := filepath.Join(out, stamp+".html")
	if err := writeBenchHTML(page, rep); err != nil {
		return err
	}
	fmt.Println()
	for _, s := range summarize(rep) {
		fmt.Printf("%-9s %3d/%-3d runs pass · %2d/%d tasks always · %.1f turns · $%.3f · %.0fs · %s tok (means per run)\n",
			s.Arm, s.Pass, s.Runs, s.Solid, len(rep.Tasks), s.Turns, s.Cost, s.Seconds, kilo(int(s.Tokens)))
	}
	abs, _ := filepath.Abs(page)
	fmt.Println("report: file://" + strings.ReplaceAll(abs, " ", "%20"))
	return nil
}

func loadBenchTasks(dir string) []Test {
	paths, _ := filepath.Glob(filepath.Join(dir, "tasks", "*.json"))
	var out []Test
	for _, p := range paths {
		b, err := os.ReadFile(p)
		var t Test
		if err == nil {
			err = json.Unmarshal(b, &t)
		}
		if err != nil || t.Task == "" {
			fmt.Fprintf(os.Stderr, "skip task %s: %v\n", p, err)
			continue
		}
		t.Name = strings.TrimSuffix(filepath.Base(p), ".json")
		out = append(out, t)
	}
	return out
}

// benchServer is the slow local service the wait tasks call ({{BASE}}).
// Every request sleeps 2s. Its data must match bench/gen_par.py.
func benchServer() (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	users := []int{3, 7, 12, 18, 21, 27, 33, 40, 44, 51}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		time.Sleep(2 * time.Second)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /item/{n}", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(r.PathValue("n"))
		if err != nil || n < 1 || n > 20 {
			http.NotFound(w, r)
			return
		}
		reply(w, map[string]any{"id": n, "value": n * 37 % 101})
	})
	mux.HandleFunc("GET /users", func(w http.ResponseWriter, r *http.Request) { reply(w, users) })
	mux.HandleFunc("GET /user/{id}/orders", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.Atoi(r.PathValue("id"))
		if !slices.Contains(users, id) {
			http.NotFound(w, r)
			return
		}
		var orders []map[string]any
		for j := 0; j < id%4+1; j++ {
			orders = append(orders, map[string]any{"n": j + 1, "amount": (id*13+j*7)%50 + 1})
		}
		reply(w, orders)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	return "http://" + ln.Addr().String(), func() { srv.Close() }, nil
}

// toolList is "Bash×3 Task×2", most used first.
func toolList(m map[string]int) string {
	type kv struct {
		k string
		v int
	}
	var l []kv
	for k, v := range m {
		l = append(l, kv{k, v})
	}
	sort.Slice(l, func(a, b int) bool { return l[a].v > l[b].v || l[a].v == l[b].v && l[a].k < l[b].k })
	var parts []string
	for _, e := range l {
		parts = append(parts, fmt.Sprintf("%s×%d", e.k, e.v))
	}
	return strings.Join(parts, " ")
}

// subagents counts calls that start a helper agent.
func subagents(m map[string]int) int { return m["Task"] + m["Agent"] }

func withBase(t Test, base string) Test {
	t.Task = strings.ReplaceAll(t.Task, "{{BASE}}", base)
	t.Check = strings.ReplaceAll(t.Check, "{{BASE}}", base)
	files := map[string]string{}
	for k, v := range t.Files {
		files[k] = strings.ReplaceAll(v, "{{BASE}}", base)
	}
	t.Files = files
	return t
}

func orDefault(m string) string {
	if m == "" {
		return "default"
	}
	return m
}

// benchOne runs one task in one arm in a fresh sandbox, then checks it.
func benchOne(o BenchOpts, self string, t Test, arm string, rep int) (r BenchRun) {
	r.Task, r.Arm = t.Name, arm
	base := ""
	if arm == "cc-code" {
		base = o.Trusted
	}
	tmp, err := os.MkdirTemp(base, "loc-bench-")
	if err != nil {
		r.Note = err.Error()
		return
	}
	defer os.RemoveAll(tmp)
	ws := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		r.Note = err.Error()
		return
	}
	for p, text := range t.Files {
		full := filepath.Join(ws, filepath.Clean("/"+p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err == nil {
			err = os.WriteFile(full, []byte(text), 0o644)
		}
		if err != nil {
			r.Note = "sandbox: " + err.Error()
			return
		}
	}
	steps := o.Steps
	if t.Steps > 0 {
		steps = t.Steps
	}

	start := time.Now()
	var answer string
	if arm == "cc-code" {
		answer, err = runCCCode(&r, tmp, ws, t.Task, o.Model,
			filepath.Join(o.Dir, "results", o.Stamp, fmt.Sprintf("%s-cc-code-%d.jsonl", t.Name, rep)))
	} else if arm == "cc" {
		answer, err = runCC(&r, ws, t.Task, o.Model, steps,
			filepath.Join(o.Dir, "results", o.Stamp, fmt.Sprintf("%s-cc-%d.jsonl", t.Name, rep)))
	} else {
		answer, err = runLoc(&r, self, tmp, ws, t.Task, o.Model, steps, arm,
			filepath.Join(o.Dir, "results", o.Stamp, fmt.Sprintf("%s-%s-%d.json", t.Name, arm, rep)))
	}
	if r.Seconds == 0 {
		r.Seconds = time.Since(start).Seconds()
	}
	r.Answer = clip(answer, 2000)
	if err != nil {
		r.Note = err.Error()
		return
	}
	if !r.Finished {
		return
	}
	r.Pass, r.Note = benchCheck(tmp, ws, t.Check, answer)
	return
}

// runCC is plain Claude Code: default tools, no user or project settings,
// no MCP, permissions bypassed so it can act headless.
func runCC(r *BenchRun, ws, task, model string, steps int, keep string) (string, error) {
	args := []string{"-p", task,
		"--output-format", "stream-json", "--verbose",
		"--setting-sources", "",
		"--strict-mcp-config",
		"--no-session-persistence",
		"--permission-mode", "bypassPermissions",
		"--max-turns", fmt.Sprint(steps),
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	ctx, cancel := context.WithTimeout(context.Background(), benchRunTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", args...)
	cmd.Env = cleanEnv()
	cmd.Dir = ws
	cmd.Stdin = strings.NewReader("")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	runErr := cmd.Run()
	if os.MkdirAll(filepath.Dir(keep), 0o755) == nil {
		os.WriteFile(keep, out.Bytes(), 0o644) // the whole stream: every tool call and result
	}
	type result struct {
		Subtype string  `json:"subtype"`
		IsError bool    `json:"is_error"`
		Result  string  `json:"result"`
		Turns   int     `json:"num_turns"`
		Cost    float64 `json:"total_cost_usd"`
		Ms      int     `json:"duration_ms"`
		Usage   struct {
			In         int `json:"input_tokens"`
			Out        int `json:"output_tokens"`
			CacheRead  int `json:"cache_read_input_tokens"`
			CacheWrite int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	var res *result
	r.Tools = map[string]int{}
	for _, line := range bytes.Split(out.Bytes(), []byte("\n")) {
		var ev struct {
			Type            string          `json:"type"`
			ParentToolUseID *string         `json:"parent_tool_use_id"`
			Message         json.RawMessage `json:"message"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "assistant":
			var m struct {
				Content []struct {
					Type string `json:"type"`
					Name string `json:"name"`
				} `json:"content"`
			}
			json.Unmarshal(ev.Message, &m)
			n := 0
			for _, c := range m.Content {
				if c.Type == "tool_use" {
					name := c.Name
					if ev.ParentToolUseID != nil {
						name = "sub:" + name // a call made inside a subagent
					}
					r.Tools[name]++
					n++
				}
			}
			r.Batch = max(r.Batch, n)
		case "result":
			res = &result{}
			json.Unmarshal(line, res)
		}
	}
	if res == nil {
		if runErr != nil {
			return "", fmt.Errorf("claude: %v %s", runErr, clip(errb.String(), 300))
		}
		return "", fmt.Errorf("claude output: no result event")
	}
	r.Turns, r.Cost = res.Turns, res.Cost
	r.Tokens = res.Usage.In + res.Usage.Out + res.Usage.CacheRead + res.Usage.CacheWrite
	r.Seconds = float64(res.Ms) / 1000
	r.Finished = !res.IsError && res.Subtype == "success"
	if !r.Finished {
		r.Note = "claude: " + res.Subtype
	}
	return res.Result, nil
}

// runLoc runs this binary on one task (V8, or bash with -bash) and reads
// the task's journal record for answer, turns and cost.
func runLoc(r *BenchRun, self, tmp, ws, task, model string, steps int, arm string, keep string) (string, error) {
	args := []string{"-root", ws, "-store", filepath.Join(tmp, "store.json"), "-q", "-steps", fmt.Sprint(steps)}
	if model != "" {
		args = append(args, "-model", model)
	}
	if strings.HasPrefix(arm, "bash") {
		args = append(args, "-bash")
	}
	if strings.HasSuffix(arm, "-tool") {
		args = append(args, "-tool")
	}
	args = append(args, task)
	ctx, cancel := context.WithTimeout(context.Background(), benchRunTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, args...)
	cmd.Env = cleanEnv() // loc's own claude inherits it
	cmd.Dir = tmp
	cmd.Stdin = strings.NewReader("")
	var errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = io.Discard, &errb
	runErr := cmd.Run()
	recs := journal(ws, 1, "")
	if len(recs) == 0 {
		return "", fmt.Errorf("no journal record (%v) %s", runErr, clip(errb.String(), 300))
	}
	rec := recs[0]
	if b, err := json.MarshalIndent(rec, "", "  "); err == nil && os.MkdirAll(filepath.Dir(keep), 0o755) == nil {
		os.WriteFile(keep, b, 0o644) // every script and its output, for reading failures later
	}
	os.RemoveAll(projectDir(ws)) // the check sees only the task's own files
	r.Turns, r.Cost, r.Tokens, r.Seconds = rec.Turns, rec.Usage.CostUSD, rec.Usage.Tokens(), rec.Seconds
	if len(rec.Steps) > 0 {
		r.Tools, r.Batch = map[string]int{"steps": len(rec.Steps)}, 1
	}
	r.Finished = rec.Finished
	if !rec.Finished {
		r.Note = rec.Failure
		return "", nil
	}
	return *rec.Answer, nil
}

// benchCheck runs the task's check in a fresh V8 context rooted at ws.
func benchCheck(tmp, ws, check, answer string) (bool, string) {
	if check == "" {
		return true, ""
	}
	eng, err := NewEngine(Config{Timeout: 30 * time.Second, MaxWait: time.Second, Root: ws,
		Store: filepath.Join(tmp, "check-store.json"), Offline: true}, noHuman)
	if err != nil {
		return false, err.Error()
	}
	defer eng.Close()
	eng.Out = io.Discard
	ans, _ := json.Marshal(answer)
	out, err := eng.Run("(function(answer){\n" + check + "\n})(" + string(ans) + ")")
	switch {
	case err != nil:
		return false, "check threw: " + firstLine(err.Error())
	case out == "false" || out == "null" || out == "undefined" || out == "0" || out == "":
		return false, "check failed"
	}
	return true, ""
}

// ----------------------------------------------------------------- report

type armSummary struct {
	Arm                          string
	Pass, Runs, Solid            int
	Turns, Cost, Seconds, Tokens float64
	PassPct                      int
}

func summarize(rep BenchReport) []armSummary {
	var out []armSummary
	for _, a := range rep.Arms {
		s := armSummary{Arm: a}
		perTask := map[string][2]int{}
		for _, r := range rep.Runs {
			if r.Arm != a {
				continue
			}
			s.Runs++
			pt := perTask[r.Task]
			pt[1]++
			if r.Pass {
				s.Pass++
				pt[0]++
			}
			perTask[r.Task] = pt
			s.Turns += float64(r.Turns)
			s.Cost += r.Cost
			s.Seconds += r.Seconds
			s.Tokens += float64(r.Tokens)
		}
		for _, pt := range perTask {
			if pt[0] == pt[1] && pt[1] > 0 {
				s.Solid++
			}
		}
		if s.Runs > 0 {
			n := float64(s.Runs)
			s.Turns, s.Cost, s.Seconds, s.Tokens = s.Turns/n, s.Cost/n, s.Seconds/n, s.Tokens/n
			s.PassPct = 100 * s.Pass / s.Runs
		}
		out = append(out, s)
	}
	return out
}

type benchCell struct {
	Pass, Runs int
	Turns      float64
	Cost       float64
	Seconds    float64
	Level      string // all, some, none
	Batch      int    // most tool calls in one message, over the runs
	Sub        int    // subagents started, over the runs
	Notes      []string
}

func writeBenchHTML(path string, rep BenchReport) error {
	cells := map[string]map[string]*benchCell{}
	for _, t := range rep.Tasks {
		cells[t] = map[string]*benchCell{}
		for _, a := range rep.Arms {
			cells[t][a] = &benchCell{}
		}
	}
	for _, r := range rep.Runs {
		c := cells[r.Task][r.Arm]
		c.Runs++
		if r.Pass {
			c.Pass++
		} else if r.Note != "" {
			c.Notes = append(c.Notes, fmt.Sprintf("#%d %s", r.Rep, firstLine(r.Note)))
		}
		c.Turns += float64(r.Turns)
		c.Cost += r.Cost
		c.Seconds += r.Seconds
		c.Batch = max(c.Batch, r.Batch)
		c.Sub += subagents(r.Tools)
	}
	type row struct {
		Task  string
		Cells []*benchCell
	}
	var rows []row
	for _, t := range rep.Tasks {
		rw := row{Task: t}
		for _, a := range rep.Arms {
			c := cells[t][a]
			if c.Runs > 0 {
				n := float64(c.Runs)
				c.Turns, c.Cost, c.Seconds = c.Turns/n, c.Cost/n, c.Seconds/n
			}
			switch {
			case c.Runs > 0 && c.Pass == c.Runs:
				c.Level = "all"
			case c.Pass > 0:
				c.Level = "some"
			default:
				c.Level = "none"
			}
			rw.Cells = append(rw.Cells, c)
		}
		rows = append(rows, rw)
	}
	names := map[string]string{"cc": "Claude Code", "cc-code": "Claude Code (code mode)", "loc": "loc (JS reply)", "bash": "bash (reply)",
		"loc-tool": "loc (js tool)", "bash-tool": "bash (tool)"}
	data := map[string]any{"Rep": rep, "Sum": summarize(rep), "Rows": rows, "Names": names}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return benchTmpl.Execute(f, data)
}

var benchTmpl = template.Must(template.New("r").Funcs(template.FuncMap{
	"f1":  func(x float64) string { return fmt.Sprintf("%.1f", x) },
	"f0":  func(x float64) string { return fmt.Sprintf("%.0f", x) },
	"usd": func(x float64) string { return fmt.Sprintf("$%.3f", x) },
	"k":   func(x float64) string { return kilo(int(x)) },
	"name": func(m map[string]string, a string) string {
		if n, ok := m[a]; ok {
			return n
		}
		return a
	},
}).Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><title>Harness bench · {{.Rep.Time}}</title>
<meta name="viewport" content="width=device-width,initial-scale=1">
<style>
:root{--bg:#fafaf9;--fg:#1c1917;--mut:#78716c;--line:#e7e5e4;--card:#fff;--ok:#16a34a;--okb:#dcfce7;--mid:#ca8a04;--midb:#fef9c3;--bad:#dc2626;--badb:#fee2e2}
@media (prefers-color-scheme:dark){:root{--bg:#0c0a09;--fg:#e7e5e4;--mut:#a8a29e;--line:#292524;--card:#1c1917;--okb:#14532d;--midb:#713f12;--badb:#7f1d1d}}
*{box-sizing:border-box}body{margin:0;padding:40px 32px;background:var(--bg);color:var(--fg);font:14px/1.45 -apple-system,BlinkMacSystemFont,"Inter",sans-serif;max-width:1100px}
h1{font-size:22px;margin:0 0 4px}.meta{color:var(--mut);margin-bottom:28px}
.arms{display:grid;grid-template-columns:repeat(auto-fit,minmax(230px,1fr));gap:14px;margin-bottom:32px}
.arm{background:var(--card);border:1px solid var(--line);border-radius:10px;padding:16px 18px}
.arm h2{font-size:14px;margin:0 0 10px;font-weight:600}.big{font-size:30px;font-weight:650;font-variant-numeric:tabular-nums}
.big small{font-size:14px;color:var(--mut);font-weight:400}.kv{display:grid;grid-template-columns:auto 1fr;gap:2px 14px;margin-top:10px;font-variant-numeric:tabular-nums}
.kv span:nth-child(odd){color:var(--mut)}
table{border-collapse:collapse;width:100%;background:var(--card);border:1px solid var(--line);border-radius:10px;overflow:hidden}
th,td{padding:9px 12px;border-bottom:1px solid var(--line);text-align:left;vertical-align:top}th{font-weight:600;font-size:13px;color:var(--mut)}
td.c{font-variant-numeric:tabular-nums;white-space:nowrap}.p{font-weight:650;padding:1px 7px;border-radius:5px}
.all .p{background:var(--okb);color:var(--ok)}.some .p{background:var(--midb);color:var(--mid)}.none .p{background:var(--badb);color:var(--bad)}
.s{color:var(--mut);font-size:12px;margin-left:6px}.n{color:var(--mut);font-size:12px;white-space:normal;margin-top:3px}
</style></head><body>
<h1>Harness bench</h1>
<div class="meta">{{.Rep.Time}} · model {{.Rep.Model}} · {{len .Rep.Tasks}} tasks × {{.Rep.Reps}} reps · max {{.Rep.Steps}} turns</div>
<div class="arms">{{range .Sum}}<div class="arm"><h2>{{name $.Names .Arm}}</h2>
<div class="big">{{.PassPct}}% <small>{{.Pass}}/{{.Runs}} runs</small></div>
<div class="kv"><span>tasks always</span><span>{{.Solid}}/{{len $.Rep.Tasks}}</span>
<span>turns</span><span>{{f1 .Turns}}</span><span>cost est</span><span>{{usd .Cost}}</span>
<span>time</span><span>{{f0 .Seconds}}s</span><span>tokens</span><span>{{k .Tokens}}</span></div></div>{{end}}</div>
<table><tr><th>task</th>{{range .Rep.Arms}}<th>{{name $.Names .}}</th>{{end}}</tr>
{{range .Rows}}<tr><td>{{.Task}}</td>{{range .Cells}}<td class="c {{.Level}}"><span class="p">{{.Pass}}/{{.Runs}}</span><span class="s">{{f1 .Turns}}t · {{usd .Cost}} · {{f0 .Seconds}}s{{if .Batch}} · max {{.Batch}} at once{{end}}{{if .Sub}} · {{.Sub}} subagents{{end}}</span>{{range .Notes}}<div class="n">{{.}}</div>{{end}}</td>{{end}}</tr>
{{end}}</table>
</body></html>
`))

// cleanEnv is this process's environment without the CLAUDE*, ANTHROPIC_*
// and MCP_* variables a parent Claude session (e.g. the desktop app) sets:
// they change claude's behaviour (code mode refuses to start, auth and
// effort follow the parent), so every arm starts as from a plain terminal.
func cleanEnv(extra ...string) []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "CLAUDE") || strings.HasPrefix(k, "ANTHROPIC_") || strings.HasPrefix(k, "MCP_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// shq quotes s for a POSIX shell.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'" }

// Opus 5.5 prices per token (input, output, cache read, cache write),
// used to estimate cc-code's cost: an interactive session reports tokens
// but no cost. They match claude -p's own estimates within ~10%.
const pIn, pOut, pRead, pWrite = 5e-6, 25e-6, 0.5e-6, 6.25e-6

// runCCCode is Claude Code with code mode on. Code mode only starts in an
// interactive terminal session, so the session runs in tmux; the run ends
// when its transcript shows a final reply and goes quiet.
func runCCCode(r *BenchRun, tmp, ws, task, model, keep string) (string, error) {
	sid := newUUID()
	prompt := filepath.Join(tmp, "prompt.txt")
	if err := os.WriteFile(prompt, []byte(task), 0o644); err != nil {
		return "", err
	}
	var unset []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "CLAUDE") || strings.HasPrefix(k, "ANTHROPIC_") || strings.HasPrefix(k, "MCP_") {
			unset = append(unset, "-u", k)
		}
	}
	cmdline := "env " + strings.Join(unset, " ") + " CLAUDE_CODE_EXPERIMENTAL_CODE_MODE=1 claude" +
		" --session-id " + sid +
		" --setting-sources '' --strict-mcp-config --permission-mode auto"
	if model != "" {
		cmdline += " --model " + shq(model)
	}
	cmdline += ` "$(cat ` + shq(prompt) + `)"`
	name := "bench-" + sid[:8]
	if out, err := exec.Command("tmux", "new-session", "-d", "-s", name, "-x", "200", "-y", "50", "-c", ws, cmdline).CombinedOutput(); err != nil {
		return "", fmt.Errorf("tmux: %v %s", err, out)
	}
	defer exec.Command("tmux", "kill-session", "-t", name).Run()

	home, _ := os.UserHomeDir()
	var path string
	deadline := time.Now().Add(benchRunTimeout)
	var lastSize int64 = -1
	var quietSince time.Time
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		if path == "" {
			m, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", sid+".jsonl"))
			if len(m) == 0 {
				continue
			}
			path = m[0]
		}
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		if fi.Size() != lastSize {
			lastSize, quietSince = fi.Size(), time.Now()
			continue
		}
		if time.Since(quietSince) < 4*time.Second {
			continue
		}
		t := readCodeTranscript(path)
		if t.ended {
			b, _ := os.ReadFile(path)
			if os.MkdirAll(filepath.Dir(keep), 0o755) == nil {
				os.WriteFile(keep, b, 0o644)
			}
			r.Turns, r.Tokens, r.Cost, r.Seconds = t.turns, t.tokens, t.cost, t.seconds
			r.Tools, r.Batch = t.tools, t.batch
			r.Finished = true
			return t.answer, nil
		}
	}
	if path != "" {
		b, _ := os.ReadFile(path)
		if os.MkdirAll(filepath.Dir(keep), 0o755) == nil {
			os.WriteFile(keep, b, 0o644)
		}
	}
	r.Note = "no final reply within " + benchRunTimeout.String()
	return "", nil
}

type codeTranscript struct {
	ended                bool
	answer               string
	turns, tokens, batch int
	cost, seconds        float64
	tools                map[string]int
}

// readCodeTranscript sums an interactive session's transcript. One API
// reply can be written as several entries with the same message id, so
// usage is counted once per id.
func readCodeTranscript(path string) codeTranscript {
	t := codeTranscript{tools: map[string]int{}}
	b, err := os.ReadFile(path)
	if err != nil {
		return t
	}
	type usage struct {
		In         int `json:"input_tokens"`
		Out        int `json:"output_tokens"`
		CacheRead  int `json:"cache_read_input_tokens"`
		CacheWrite int `json:"cache_creation_input_tokens"`
	}
	seen := map[string]usage{}
	perMsg := map[string]int{}
	seenTool := map[string]bool{}
	var first, last time.Time
	var lastStop, lastID string
	texts := map[string][]string{}
	for _, line := range bytes.Split(b, []byte("\n")) {
		var ev struct {
			Type      string    `json:"type"`
			Timestamp time.Time `json:"timestamp"`
			Message   struct {
				ID      string `json:"id"`
				Stop    string `json:"stop_reason"`
				Usage   usage  `json:"usage"`
				Content []struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		// The first user entry's content is a plain string, not blocks, so
		// read type and time on their own: the run starts there.
		var head struct {
			Type      string    `json:"type"`
			Timestamp time.Time `json:"timestamp"`
		}
		if json.Unmarshal(line, &head) == nil && head.Type == "user" && first.IsZero() {
			first = head.Timestamp
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "assistant":
			m := ev.Message
			if u := m.Usage; u.In+u.Out+u.CacheRead+u.CacheWrite > 0 {
				seen[m.ID] = u
			}
			for _, c := range m.Content {
				switch c.Type {
				case "tool_use":
					if !seenTool[c.ID] {
						seenTool[c.ID] = true
						t.tools[c.Name]++
						perMsg[m.ID]++
						t.batch = max(t.batch, perMsg[m.ID])
					}
				case "text":
					texts[m.ID] = append(texts[m.ID], c.Text)
				}
			}
			last, lastStop, lastID = ev.Timestamp, m.Stop, m.ID
		}
	}
	for _, u := range seen {
		t.turns++
		t.tokens += u.In + u.Out + u.CacheRead + u.CacheWrite
		t.cost += float64(u.In)*pIn + float64(u.Out)*pOut + float64(u.CacheRead)*pRead + float64(u.CacheWrite)*pWrite
	}
	if !first.IsZero() && !last.IsZero() {
		t.seconds = last.Sub(first).Seconds()
	}
	t.ended = lastStop == "end_turn"
	t.answer = strings.Join(texts[lastID], "\n")
	return t
}

func newUUID() string {
	b := make([]byte, 16)
	if f, err := os.Open("/dev/urandom"); err == nil {
		io.ReadFull(f, b)
		f.Close()
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
