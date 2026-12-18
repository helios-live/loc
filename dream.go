package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// The dream state: while no task runs, the agent replays past work with one
// candidate change to its lessons or prelude, scores it against the current
// rules, and keeps the change only if it wins. Only the lessons and preludes
// change here; the Go harness itself is never rewritten.

// ------------------------------------------------------------------ tests

// Test is one task to replay. Written by hand in <layer>/tests/*.json, or
// taken from the project journal (Source "journal": pass = done() called).
type Test struct {
	Name   string            `json:"-"`
	Source string            `json:"-"` // "harness", "project" or "journal"
	Task   string            `json:"task"`
	Check  string            `json:"check,omitempty"` // JS function body; gets `answer`; truthy = pass
	Files  map[string]string `json:"files,omitempty"` // written into the sandbox first
	Fresh  bool              `json:"fresh,omitempty"` // start from an empty workspace, not a copy of the project
	Steps  int               `json:"steps,omitempty"`
}

func loadTests(l Layer) []Test {
	paths, _ := filepath.Glob(filepath.Join(l.Dir, "tests", "*.json"))
	var out []Test
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var t Test
		if err := json.Unmarshal(b, &t); err != nil || t.Task == "" {
			fmt.Fprintf(os.Stderr, "skip test %s: %v\n", p, err)
			continue
		}
		t.Name = l.Scope + "/" + strings.TrimSuffix(filepath.Base(p), ".json")
		t.Source = l.Scope
		if l.Scope == "harness" {
			t.Fresh = true // harness tests can't depend on any one project
		}
		out = append(out, t)
	}
	return out
}

// journal reads the project's task records, newest first; with after set,
// only records journaled after that file name.
func journal(root string, n int, after string) []*Record {
	paths, _ := filepath.Glob(filepath.Join(projectDir(root), "journal", "*.json"))
	sort.Sort(sort.Reverse(sort.StringSlice(paths)))
	var out []*Record
	for _, p := range paths {
		if len(out) >= n || (after != "" && filepath.Base(p) <= after) {
			break
		}
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var r Record
		if json.Unmarshal(b, &r) == nil {
			out = append(out, &r)
		}
	}
	return out
}

// journalTests replays recent finished tasks that never needed the human.
func journalTests(recs []*Record, n int) []Test {
	seen := map[string]bool{}
	var out []Test
	for _, r := range recs {
		if len(out) >= n {
			break
		}
		if !r.Finished || r.Asked || seen[r.Task] {
			continue
		}
		seen[r.Task] = true
		out = append(out, Test{
			Name:   fmt.Sprintf("journal/%d", len(out)+1),
			Source: "journal",
			Task:   r.Task,
		})
	}
	return out
}

// ------------------------------------------------------------- evaluation

type DreamOpts struct {
	Model    string
	Root     string
	Store    string
	Steps    int
	Timeout  time.Duration
	MaxWait  time.Duration
	Tries    int
	MaxTests int
	Par      int
	Reps     int
	Force    bool // dream over journals already processed by a past sleep too
	UI       *UI
	Stop     func() bool // true when the human is back; the sleep ends early
}

// noHuman is the ask() input in a dream: nobody is there.
func noHuman() (string, bool) { return "", false }

func (o DreamOpts) stopped() bool { return o.Stop != nil && o.Stop() }

type Result struct {
	Test   string  `json:"test"`
	Pass   bool    `json:"pass"`
	Turns  int     `json:"turns"`
	Errors int     `json:"errors"`
	Cost   float64 `json:"cost_usd"`
	Tokens int     `json:"tokens"`
	Note   string  `json:"note,omitempty"`
}

type Score struct {
	Pass    int      `json:"pass"`
	N       int      `json:"n"`
	Turns   int      `json:"turns"`
	Errors  int      `json:"errors"`
	Cost    float64  `json:"cost_usd"`
	Tokens  int      `json:"tokens"`
	Results []Result `json:"results"`
}

func (s Score) String() string {
	return fmt.Sprintf("%d/%d pass · %d turns · %d errors · $%.3f est · %s tok",
		s.Pass, s.N, s.Turns, s.Errors, s.Cost, kilo(s.Tokens))
}

func (s Score) passed(name string) bool {
	for _, r := range s.Results {
		if r.Test == name {
			return r.Pass
		}
	}
	return false
}

// better: nothing that passed may fail, and the candidate must either pass
// more or do the same work clearly cheaper (fewer turns or lower cost).
func better(cand, base Score) (bool, string) {
	for _, r := range base.Results {
		if r.Pass && !cand.passed(r.Test) {
			return false, "broke " + r.Test
		}
	}
	switch {
	case cand.Pass > base.Pass:
		return true, fmt.Sprintf("passes %d more", cand.Pass-base.Pass)
	case cand.Pass < base.Pass:
		return false, "passes fewer"
	case base.Turns > 0 && float64(cand.Turns) <= 0.85*float64(base.Turns) && cand.Cost <= 1.1*base.Cost:
		return true, fmt.Sprintf("turns %d → %d", base.Turns, cand.Turns)
	case base.Cost > 0 && cand.Cost <= 0.8*base.Cost && cand.Turns <= base.Turns:
		return true, fmt.Sprintf("cost $%.3f → $%.3f", base.Cost, cand.Cost)
	}
	return false, "no clear gain"
}

// evaluate runs every test in its own sandbox with the given layers.
func evaluate(o DreamOpts, tests []Test, layers []Layer) Score {
	results := make([]Result, len(tests))
	sem := make(chan struct{}, max(1, o.Par))
	var wg sync.WaitGroup
	prog := newProgress(o.UI, len(tests)*max(1, o.Reps))
	defer prog.stop()
	for i, t := range tests {
		wg.Add(1)
		go func(i int, t Test) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			// One run is noisy, so each test runs Reps times: it passes only
			// if every run passes; turns, errors and cost add up.
			r := Result{Test: t.Name, Pass: true}
			for k := 0; k < max(1, o.Reps); k++ {
				if o.stopped() {
					r.Pass, r.Note = false, "interrupted"
					break
				}
				tag := t.Name
				if o.Reps > 1 {
					tag = fmt.Sprintf("%s #%d", t.Name, k+1)
				}
				t0 := prog.start(tag)
				one := runTest(o, t, layers)
				prog.finish(tag, t0, one)
				r.Pass = r.Pass && one.Pass
				r.Turns += one.Turns
				r.Errors += one.Errors
				r.Cost += one.Cost
				r.Tokens += one.Tokens
				if one.Note != "" {
					r.Note = one.Note
				}
			}
			results[i] = r
		}(i, t)
	}
	wg.Wait()

	s := Score{N: len(tests), Results: results}
	for _, r := range results {
		if r.Pass {
			s.Pass++
		}
		s.Turns += r.Turns
		s.Errors += r.Errors
		s.Cost += r.Cost
		s.Tokens += r.Tokens
	}
	return s
}

func runTest(o DreamOpts, t Test, layers []Layer) (res Result) {
	res.Test = t.Name
	tmp, err := os.MkdirTemp("", "loc-dream-")
	if err != nil {
		res.Note = err.Error()
		return
	}
	defer os.RemoveAll(tmp)

	ws := filepath.Join(tmp, "ws")
	store := filepath.Join(tmp, "store.json")
	if t.Fresh {
		err = os.MkdirAll(ws, 0o755)
	} else {
		err = copyTree(o.Root, ws)
		if err == nil {
			err = copyFile(o.Store, store)
		}
	}
	for p, text := range t.Files {
		if err != nil {
			break
		}
		full := filepath.Join(ws, filepath.Clean("/"+p))
		if err = os.MkdirAll(filepath.Dir(full), 0o755); err == nil {
			err = os.WriteFile(full, []byte(text), 0o644)
		}
	}
	if err != nil {
		res.Note = "sandbox: " + err.Error()
		return
	}

	// No human in a dream: ask() fails at once.
	eng, err := NewEngine(Config{Timeout: o.Timeout, MaxWait: o.MaxWait, Root: ws, Store: store, Offline: true, QRoot: o.Root},
		noHuman)
	if err != nil {
		res.Note = err.Error()
		return
	}
	defer eng.Close()
	eng.Out = io.Discard
	if err := loadPreludes(eng, layers...); err != nil {
		res.Note = err.Error()
		return
	}
	cl, err := StartClaude(o.Model, buildPrompt(layers...))
	if err != nil {
		res.Note = err.Error()
		return
	}
	defer cl.Close()

	steps := o.Steps
	if t.Steps > 0 {
		steps = t.Steps
	}
	rec := runTask(cl, eng, t.Task, TaskOpts{Steps: steps, Quiet: true}, nil)
	res.Turns, res.Errors = rec.Turns, rec.Errors()
	res.Cost, res.Tokens = rec.Usage.CostUSD, rec.Usage.Tokens()
	res.Pass = rec.Finished
	if !rec.Finished {
		res.Note = rec.Failure
		return
	}
	if t.Check != "" {
		ans, _ := json.Marshal(*rec.Answer)
		out, err := eng.Run("(function(answer){\n" + t.Check + "\n})(" + string(ans) + ")")
		switch {
		case err != nil:
			res.Pass, res.Note = false, "check threw: "+firstLine(err.Error())
		case out == "false" || out == "null" || out == "undefined" || out == "0" || out == "":
			res.Pass, res.Note = false, "check failed"
		}
	}
	return
}

// ---------------------------------------------------------------- dreamer

const dreamPrompt = `You improve an AI agent while it sleeps. The agent is a model whose every reply is a JavaScript script, run in a persistent V8 context; the result comes back as its next turn. Its base system prompt is given below.

You can change two layers, each made of:
  lessons  short text appended to the agent's system prompt
  prelude  JavaScript run in every fresh context before the first task; define helpers on globalThis

The layers:
  harness  applies to EVERY project. Only general habits for working in this JS harness: how to explore before acting, how to split work across scripts, useful generic helpers.
  project  applies only to THIS workspace: its files, domain, conventions, project-specific helpers.
Pick "project" unless the change would help in any project. Never put this project's file names, domain or data into the harness layer.

You get: recent task journals (every script and its result, with turns, errors and estimated cost), both layers' current lessons and preludes, the names of the replay tests (not their checks), and the experiments already tried with their scores.

Find the most costly pattern: wasted turns, errors, wrong guesses about data, repeated boilerplate. Propose ONE change that targets it. Rewrite the chosen layer's lessons and prelude in full: keep what still helps, drop what doesn't, at most ~30 lines of lessons. Every prelude helper must be documented in that layer's lessons with its signature, or the agent won't know it exists. The prelude must not do I/O or depend on files existing. Don't repeat an experiment that already failed.

You run alone: nobody answers while you dream. If only the human can settle something (a preference, a fact the journals don't show), you may add ONE short question in "question"; it is saved and shown to them later, never asked now. Only ask what their answer would really change, never what the evidence can settle, and never repeat a question that is already waiting or answered. Use the human's answers: fold lasting ones into the right layer's lessons.

Reply with ONLY a JSON object, no prose, no fences:
{"scope":"project"|"harness","lessons":"<full new text>","prelude":"<full new JS>","why":"<one sentence: the pattern and how this fixes it>","question":"<optional>"}
or, if nothing is worth trying: {"stop":"<reason>","question":"<optional>"}`

type Proposal struct {
	Scope    string `json:"scope"`
	Lessons  string `json:"lessons"`
	Prelude  string `json:"prelude"`
	Why      string `json:"why"`
	Stop     string `json:"stop"`
	Question string `json:"question"`
}

type Experiment struct {
	Time     string `json:"time"`
	Scope    string `json:"scope"`
	Why      string `json:"why"`
	Base     Score  `json:"base"`
	Cand     Score  `json:"cand"`
	Kept     bool   `json:"kept"`
	Verdict  string `json:"verdict"`
	Version  string `json:"version,omitempty"` // layer version after the change, when kept
	Rejected string `json:"rejected,omitempty"`
}

func dreamContext(o DreamOpts, recs []*Record, h, p Layer, tests []Test, tried []Experiment) string {
	var b strings.Builder
	b.WriteString("BASE SYSTEM PROMPT:\n" + systemPrompt + "\n\n")
	for _, l := range []Layer{h, p} {
		fmt.Fprintf(&b, "=== %s layer (version %s)\nlessons:\n%s\nprelude:\n%s\n\n", l.Scope, l.Version(), orNone(l.Lessons), orNone(l.Prelude))
	}
	b.WriteString("=== replay tests\n")
	for _, t := range tests {
		fmt.Fprintf(&b, "- %s: %s\n", t.Name, clip(t.Task, 200))
	}
	b.WriteString("\n=== experiments already tried (newest last)\n")
	if len(tried) == 0 {
		b.WriteString("(none)\n")
	}
	for _, e := range tried {
		fmt.Fprintf(&b, "- [%s] kept=%v %s · %s · base %s · cand %s\n", e.Scope, e.Kept, e.Verdict, e.Why, e.Base, e.Cand)
	}
	b.WriteString("\n=== questions for the human\n" + questionsForDream(o.Root) + "\n")
	b.WriteString("\n=== recent task journals (newest first)\n")
	for _, r := range recs {
		fmt.Fprintf(&b, "\n--- TASK: %s\n%s · finished=%v %s\n", clip(r.Task, 500), r.Summary(), r.Finished, r.Failure)
		for i, s := range r.Steps {
			fmt.Fprintf(&b, "[script %d]\n%s\n[result]\n%s\n", i+1, clip(s.Code, 1500), clip(s.Feedback, 1000))
		}
	}
	return b.String()
}

func propose(o DreamOpts, ctx string) (*Proposal, Turn, error) {
	cl, err := StartClaude(o.Model, dreamPrompt)
	if err != nil {
		return nil, Turn{}, err
	}
	defer cl.Close()
	reply, turn, err := cl.Ask(ctx)
	if err != nil {
		return nil, turn, err
	}
	reply = stripFences(reply)
	if i, j := strings.Index(reply, "{"), strings.LastIndex(reply, "}"); i >= 0 && j > i {
		reply = reply[i : j+1]
	}
	var p Proposal
	if err := json.Unmarshal([]byte(reply), &p); err != nil {
		return nil, turn, fmt.Errorf("dreamer reply is not JSON: %w", err)
	}
	if p.Stop == "" && p.Scope != "harness" && p.Scope != "project" {
		return nil, turn, fmt.Errorf("dreamer picked unknown scope %q", p.Scope)
	}
	return &p, turn, nil
}

// ------------------------------------------------------------------ sleep

// hasNewWork: a task was journaled since the last full sleep.
func hasNewWork(root string) bool {
	newest := newestJournal(root)
	return newest != "" && newest > sleptUpTo(root)
}

// sleptUpTo is the newest journal a full sleep has already processed.
func sleptUpTo(root string) string {
	b, _ := os.ReadFile(filepath.Join(projectDir(root), "slept"))
	return strings.TrimSpace(string(b))
}

func newestJournal(root string) string {
	paths, _ := filepath.Glob(filepath.Join(projectDir(root), "journal", "*.json"))
	if len(paths) == 0 {
		return ""
	}
	sort.Strings(paths)
	return filepath.Base(paths[len(paths)-1])
}

// ErrNothingNew: every journal was already processed by a past sleep.
var ErrNothingNew = errors.New("nothing new since the last sleep (force it: -sleep -force, or /sleep force in the REPL)")

// sleepPhase dreams once. changed reports whether any layer was rewritten.
func sleepPhase(o DreamOpts) (changed bool, err error) {
	ui := o.UI
	h := loadLayer("harness", harnessDir())
	p := loadLayer("project", projectDir(o.Root))

	// The dreamer reads only journals no full sleep has processed yet, unless
	// forced. Replay tests still come from all recent journals: they guard
	// against breaking old work.
	all := journal(o.Root, 8, "")
	if len(all) == 0 {
		return false, errors.New("nothing to dream about: the project journal is empty (run some tasks first)")
	}
	recs := all
	if !o.Force {
		recs = journal(o.Root, 8, sleptUpTo(o.Root))
		if len(recs) == 0 {
			return false, ErrNothingNew
		}
	}
	ptests := append(loadTests(p), journalTests(all, o.MaxTests)...)
	htests := loadTests(h)
	if len(ptests)+len(htests) == 0 {
		return false, errors.New("no tests: no finished tasks in the journal and no tests/*.json")
	}
	// A project change is judged on the project's tests; a harness change on
	// the harness tests plus this project's, so it can't win here by losing
	// elsewhere.
	testsFor := func(scope string) []Test {
		if scope == "harness" {
			return append(append([]Test{}, htests...), ptests...)
		}
		return ptests
	}

	tried := append(readLog(h.Dir), readLog(p.Dir)...)
	sort.Slice(tried, func(i, j int) bool { return tried[i].Time < tried[j].Time })
	if len(tried) > 12 {
		tried = tried[len(tried)-12:]
	}

	var spent Turn
	baselines := map[string]Score{}
	baseline := func(scope string) Score {
		if s, ok := baselines[scope]; ok {
			return s
		}
		ui.rule(cBold+cCyan, "baseline · "+scope)
		s := evaluate(o, testsFor(scope), []Layer{h, p})
		printScore(ui, s)
		spent.CostUSD += s.Cost
		baselines[scope] = s
		return s
	}

	covered := newestJournal(o.Root)
	ui.rule(cBold+cMagenta, fmt.Sprintf("SLEEP  %d journals · %d project tests · %d harness tests", len(recs), len(ptests), len(htests)))
	interrupted := false
	for try := 1; try <= o.Tries; try++ {
		if o.stopped() {
			interrupted = true
			break
		}
		fmt.Println()
		ui.rule(cBold+cCyan, fmt.Sprintf("dream %d/%d", try, o.Tries))
		prop, turn, err := propose(o, dreamContext(o, recs, h, p, append(append([]Test{}, ptests...), htests...), tried))
		spent.Add(turn)
		if err != nil {
			ui.block(cRed, "error", err.Error())
			continue
		}
		if prop.Question != "" {
			ui.block(cGray, "question for later", prop.Question+"\n→ "+queueQuestion(o.Root, "dream", prop.Question, prop.Why))
		}
		if prop.Stop != "" {
			ui.block(cGray, "stop", prop.Stop)
			break
		}
		ui.block(cYellow, prop.Scope, prop.Why)

		cand := Layer{Scope: prop.Scope, Lessons: strings.TrimSpace(prop.Lessons), Prelude: strings.TrimSpace(prop.Prelude)}
		layers := []Layer{h, p}
		if prop.Scope == "harness" {
			cand.Dir, layers[0] = h.Dir, cand
		} else {
			cand.Dir, layers[1] = p.Dir, cand
		}
		exp := Experiment{Time: time.Now().Format(time.RFC3339), Scope: prop.Scope, Why: prop.Why}

		// A prelude that doesn't even load is rejected without spending a run.
		if err := checkPrelude(o, layers); err != nil {
			exp.Rejected, exp.Verdict = err.Error(), "prelude doesn't load"
			ui.block(cRed, "rejected", err.Error())
		} else {
			exp.Base = baseline(prop.Scope)
			ui.rule(cBold+cCyan, "candidate · "+prop.Scope)
			exp.Cand = evaluate(o, testsFor(prop.Scope), layers)
			spent.CostUSD += exp.Cand.Cost
			if o.stopped() {
				// Partial scores prove nothing: drop the experiment unlogged.
				interrupted = true
				ui.block(cGray, "woken", "experiment dropped")
				break
			}
			printScore(ui, exp.Cand)
			exp.Kept, exp.Verdict = better(exp.Cand, exp.Base)
		}

		if exp.Kept {
			if err := promote(cand); err != nil {
				return changed, err
			}
			changed = true
			exp.Version = cand.Version()
			ui.block(cGreen, "kept", fmt.Sprintf("%s layer → %s (%s)", cand.Scope, cand.Version(), exp.Verdict))
			if prop.Scope == "harness" {
				h = cand
			} else {
				p = cand
			}
			delete(baselines, "harness")
			delete(baselines, "project")
		} else {
			ui.block(cGray, "dropped", exp.Verdict)
		}
		appendLog(cand.Dir, exp)
		tried = append(tried, exp)
	}
	if !interrupted {
		os.MkdirAll(p.Dir, 0o755)
		os.WriteFile(filepath.Join(p.Dir, "slept"), []byte(covered+"\n"), 0o644)
	}
	fmt.Println()
	ui.rule(cBold+cGreen, fmt.Sprintf("awake · sleep cost ~$%.3f est", spent.CostUSD))
	return changed, nil
}

func checkPrelude(o DreamOpts, layers []Layer) error {
	tmp, err := os.MkdirTemp("", "loc-prelude-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	eng, err := NewEngine(Config{Timeout: o.Timeout, MaxWait: o.MaxWait, Root: tmp, Store: filepath.Join(tmp, "s.json"), Offline: true},
		noHuman)
	if err != nil {
		return err
	}
	defer eng.Close()
	return loadPreludes(eng, layers...)
}

// progress prints a line as each test run starts and ends, and a heartbeat
// while runs are going, so a long evaluation is never silent.
type progress struct {
	ui      *UI
	mu      sync.Mutex
	total   int
	done    int
	running map[string]time.Time
	begin   time.Time
	quit    chan struct{}
}

func newProgress(ui *UI, total int) *progress {
	p := &progress{ui: ui, total: total, running: map[string]time.Time{}, begin: time.Now(), quit: make(chan struct{})}
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-p.quit:
				return
			case <-t.C:
				p.mu.Lock()
				var names []string
				for n := range p.running {
					names = append(names, n)
				}
				sort.Strings(names)
				p.line(cGray, fmt.Sprintf("… %d/%d done · %s · running: %s", p.done, p.total, dur(time.Since(p.begin)), strings.Join(names, ", ")))
				p.mu.Unlock()
			}
		}
	}()
	return p
}

func (p *progress) stop() { close(p.quit) }

// line prints one gutter line; the caller holds mu.
func (p *progress) line(c, text string) {
	if p.ui == nil {
		return
	}
	fmt.Println(p.ui.paint(c, "┃ ") + p.ui.paint(cDim, text))
}

func (p *progress) start(tag string) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	p.running[tag] = now
	p.line(cGray, "▸ "+tag)
	return now
}

func (p *progress) finish(tag string, t0 time.Time, r Result) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.running, tag)
	p.done++
	mark, c := "✔", cGreen
	if !r.Pass {
		mark, c = "✘", cRed
	}
	l := fmt.Sprintf("%s %s · %d turns · $%.3f · %s · [%d/%d]", mark, tag, r.Turns, r.Cost, dur(time.Since(t0)), p.done, p.total)
	if !r.Pass && r.Note != "" {
		l += " · " + clip(firstLine(r.Note), 80)
	}
	p.line(c, l)
}

func dur(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return d.String()
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func printScore(ui *UI, s Score) {
	var lines []string
	for _, r := range s.Results {
		mark := "✔"
		if !r.Pass {
			mark = "✘"
		}
		l := fmt.Sprintf("%s %-14s %2d turns · %d err · $%.3f", mark, r.Test, r.Turns, r.Errors, r.Cost)
		if r.Note != "" {
			l += " · " + firstLine(r.Note)
		}
		lines = append(lines, l)
	}
	lines = append(lines, "= "+s.String())
	ui.block(cGray, "score", strings.Join(lines, "\n"))
}

// ------------------------------------------------------- history and undo

// promote snapshots the layer's current files into history/, then writes
// the new ones.
func promote(l Layer) error {
	if err := snapshot(l.Dir); err != nil {
		return err
	}
	if err := writeOrRemove(filepath.Join(l.Dir, "lessons.md"), l.Lessons); err != nil {
		return err
	}
	return writeOrRemove(filepath.Join(l.Dir, "prelude.js"), l.Prelude)
}

func snapshot(dir string) error {
	snap := filepath.Join(dir, "history", time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(snap, 0o755); err != nil {
		return err
	}
	for _, f := range []string{"lessons.md", "prelude.js"} {
		if err := copyFile(filepath.Join(dir, f), filepath.Join(snap, f)); err != nil {
			return err
		}
	}
	return nil
}

// undo restores the layer to its state before the last kept change.
func undo(scope, root string) error {
	dir := harnessDir()
	if scope == "project" {
		dir = projectDir(root)
	} else if scope != "harness" {
		return fmt.Errorf("undo: scope must be harness or project, got %q", scope)
	}
	snaps, _ := filepath.Glob(filepath.Join(dir, "history", "*"))
	var last string
	for _, s := range snaps {
		if fi, err := os.Stat(s); err == nil && fi.IsDir() && !strings.HasSuffix(s, ".undone") {
			last = s
		}
	}
	if last == "" {
		return fmt.Errorf("undo: no %s history", scope)
	}
	for _, f := range []string{"lessons.md", "prelude.js"} {
		b, _ := os.ReadFile(filepath.Join(last, f))
		if err := writeOrRemove(filepath.Join(dir, f), string(b)); err != nil {
			return err
		}
	}
	fmt.Printf("%s layer restored to %s\n", scope, filepath.Base(last))
	return os.Rename(last, last+".undone")
}

func appendLog(dir string, e Experiment) {
	os.MkdirAll(dir, 0o755)
	f, err := os.OpenFile(filepath.Join(dir, "log.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dream log:", err)
		return
	}
	defer f.Close()
	b, _ := json.Marshal(e)
	f.Write(append(b, '\n'))
}

func readLog(dir string) []Experiment {
	b, err := os.ReadFile(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		return nil
	}
	var out []Experiment
	for _, l := range strings.Split(string(b), "\n") {
		var e Experiment
		if json.Unmarshal([]byte(l), &e) == nil && e.Time != "" {
			out = append(out, e)
		}
	}
	return out
}

// ------------------------------------------------------------------ files

// copyTree copies a workspace, leaving out its dream folder and symlinks.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if rel == dreamDirName {
			return filepath.SkipDir
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type().IsRegular():
			return copyFile(p, target)
		}
		return nil
	})
}

// copyFile copies src to dst; a missing src is not an error.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func writeOrRemove(path, text string) error {
	if strings.TrimSpace(text) == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.TrimSpace(text)+"\n"), 0o644)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("… [%d more chars]", len(s)-n)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func orNone(s string) string {
	if s == "" {
		return "(empty)"
	}
	return s
}
