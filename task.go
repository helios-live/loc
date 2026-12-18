package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// --------------------------------------------------------------- layers
//
// What the dream state may change lives in two layers, each a folder:
//
//   harness  <binary dir>/dream     applies to every project
//   project  <root>/.dream          applies only to this workspace
//
// Each holds lessons.md (appended to the system prompt), prelude.js (run in
// every fresh V8 context, harness first), tests/*.json, history/ and
// log.jsonl. The project folder also holds journal/, one file per task.

const dreamDirName = ".dream"

type Layer struct {
	Scope   string // "harness" or "project"
	Dir     string
	Lessons string
	Prelude string
}

func loadLayer(scope, dir string) Layer {
	l := Layer{Scope: scope, Dir: dir}
	if b, err := os.ReadFile(filepath.Join(dir, "lessons.md")); err == nil {
		l.Lessons = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(filepath.Join(dir, "prelude.js")); err == nil {
		l.Prelude = strings.TrimSpace(string(b))
	}
	return l
}

// Version is a short hash of what the layer feeds the model.
func (l Layer) Version() string {
	h := sha256.Sum256([]byte(l.Lessons + "\x00" + l.Prelude))
	return hex.EncodeToString(h[:4])
}

func harnessDir() string {
	exe, err := os.Executable()
	if err != nil {
		return "dream"
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return filepath.Join(filepath.Dir(exe), "dream")
}

func projectDir(root string) string { return filepath.Join(root, dreamDirName) }

// buildPrompt is the base system prompt plus each layer's lessons.
func buildPrompt(layers ...Layer) string { return buildPromptFrom(systemPrompt, layers...) }

// buildPromptFrom is buildPrompt on another base prompt (tool mode).
func buildPromptFrom(base string, layers ...Layer) string {
	var b strings.Builder
	b.WriteString(base)
	for _, l := range layers {
		if l.Lessons == "" {
			continue
		}
		if l.Scope == "harness" {
			b.WriteString("\n\nLessons for working in this harness:\n")
		} else {
			b.WriteString("\n\nLessons for this project:\n")
		}
		b.WriteString(l.Lessons)
	}
	return b.String()
}

// loadPreludes runs each layer's prelude.js in the engine, harness first.
func loadPreludes(eng *Engine, layers ...Layer) error {
	for _, l := range layers {
		if l.Prelude == "" {
			continue
		}
		if _, err := eng.Run(l.Prelude); err != nil {
			return fmt.Errorf("%s prelude: %w", l.Scope, err)
		}
	}
	eng.logs = nil
	return nil
}

// ---------------------------------------------------------------- journal

type Step struct {
	Code     string `json:"code"`
	Feedback string `json:"feedback"`
	Error    bool   `json:"error,omitempty"`
}

type Record struct {
	Time     string            `json:"time"`
	Task     string            `json:"task"`
	Steps    []Step            `json:"steps"`
	Answer   *string           `json:"answer"`
	Finished bool              `json:"finished"`
	Asked    bool              `json:"asked,omitempty"`
	Failure  string            `json:"failure,omitempty"`
	Turns    int               `json:"turns"`
	Usage    Turn              `json:"usage"`
	Seconds  float64           `json:"seconds"`
	Versions map[string]string `json:"versions"`
}

func (r *Record) Errors() int {
	n := 0
	for _, s := range r.Steps {
		if s.Error {
			n++
		}
	}
	return n
}

// Summary is the one-line cost of a task: turns, estimated cost, tokens.
func (r *Record) Summary() string {
	return fmt.Sprintf("%d turns · %d errors · $%.3f est · %s tok · %.0fs",
		r.Turns, r.Errors(), r.Usage.CostUSD, kilo(r.Usage.Tokens()), r.Seconds)
}

func kilo(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprint(n)
}

func saveRecord(root string, r *Record) error {
	dir := filepath.Join(projectDir(root), "journal")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(r, "", "  ")
	name := time.Now().Format("20060102-150405.000") + ".json"
	return os.WriteFile(filepath.Join(dir, name), b, 0o644)
}

// ------------------------------------------------------------------- task

type TaskOpts struct {
	Steps int
	Quiet bool
	UI    *UI

	// OnStep sees every script and its outcome as it happens (serve mode
	// turns them into progress for the chat). Optional.
	OnStep func(code, feedback string, isErr bool)
	// Stop is checked before each step; true ends the task early. Optional.
	Stop func() bool
}

// runTask drives one task to done() or to the step limit, and records it.
func runTask(cl *Claude, eng *Engine, task string, o TaskOpts, versions map[string]string) *Record {
	eng.done, eng.asked = nil, false
	rec := &Record{Time: time.Now().Format(time.RFC3339), Task: task, Versions: versions}
	start := time.Now()
	defer func() {
		rec.Seconds = time.Since(start).Seconds()
		rec.Asked = eng.asked
	}()

	prompt := "TASK: " + task
	if !o.Quiet {
		o.UI.task(task)
	}
	for i := 0; i < o.Steps; i++ {
		if o.Stop != nil && o.Stop() {
			rec.Failure = "stopped"
			return rec
		}
		reply, turn, err := cl.Ask(prompt)
		rec.Turns++
		rec.Usage.Add(turn)
		if err != nil {
			rec.Failure = "claude: " + err.Error()
			if !o.Quiet {
				fmt.Fprintln(os.Stderr, "claude:", err)
			}
			return rec
		}
		code := stripFences(reply)
		if !o.Quiet {
			o.UI.step(i+1, o.Steps)
			o.UI.block(cYellow, "js", code)
		}

		res, runErr := eng.Run(code)
		var fb strings.Builder
		if len(eng.logs) > 0 {
			fb.WriteString("LOG:\n" + strings.Join(eng.logs, "\n") + "\n")
		}
		if runErr != nil {
			fb.WriteString("ERROR: " + runErr.Error())
		} else {
			fb.WriteString("RESULT: " + res)
		}
		rec.Steps = append(rec.Steps, Step{Code: code, Feedback: fb.String(), Error: runErr != nil})
		if o.OnStep != nil {
			o.OnStep(code, fb.String(), runErr != nil)
		}
		if !o.Quiet {
			if len(eng.logs) > 0 {
				o.UI.block(cGray, "log", strings.Join(eng.logs, "\n"))
			}
			if runErr != nil {
				o.UI.block(cRed, "error", runErr.Error())
			} else {
				o.UI.block(cGreen, "result", res)
			}
		}

		if eng.done != nil {
			rec.Answer, rec.Finished = eng.done, true
			if o.UI != nil {
				o.UI.answer(*eng.done)
			}
			return rec
		}
		prompt = fb.String()
	}
	rec.Failure = fmt.Sprintf("gave up after %d steps", o.Steps)
	if !o.Quiet {
		fmt.Fprintln(os.Stderr, o.UI.paint(cRed+cBold, "✘ "+rec.Failure))
	}
	return rec
}
