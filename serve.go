package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Serve mode: loc stands in for the claude CLI behind metatron. metatron
// starts its model process as
//
//	<binary> -p --input-format stream-json --output-format stream-json
//	         --verbose --permission-mode … [--model m] [--effort e]
//	         [--append-system-prompt …] [--resume id] [extra args]
//
// so pointing metatron's claude.binary at loc makes loc the agent's brain:
// each chat message becomes a task, each script a progress step, and done()
// the reply. The inner claude keeps its session on disk, and its session id
// is the one metatron stores and resumes.

// isServeArgs reports whether we were started the way metatron starts claude.
func isServeArgs(args []string) bool {
	for i, a := range args {
		if a == "--input-format" && i+1 < len(args) && args[i+1] == "stream-json" {
			return true
		}
	}
	return false
}

type serveArgs struct {
	model, effort, appendPrompt, resume string
	steps                               int
}

// parseServeArgs reads the claude-style flags we care about and skips the
// rest (permission mode, allowed tools, verbose…), which mean nothing here.
func parseServeArgs(args []string) serveArgs {
	sa := serveArgs{steps: 30}
	val := func(i int) string {
		if i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--model":
			sa.model = val(i)
			i++
		case "--effort":
			sa.effort = val(i)
			i++
		case "--append-system-prompt":
			sa.appendPrompt = val(i)
			i++
		case "--resume":
			sa.resume = val(i)
			i++
		case "--loc-steps":
			fmt.Sscan(val(i), &sa.steps)
			i++
		case "--input-format", "--output-format", "--permission-mode":
			i++
		}
	}
	return sa
}

// emitter writes stream-json lines to stdout, one at a time.
type emitter struct {
	mu sync.Mutex
	w  io.Writer
}

func (e *emitter) emit(v any) {
	b, _ := json.Marshal(v)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.w.Write(append(b, '\n'))
}

// termBuf collects term.write output during a step; it reaches the chat as
// narration with the step.
type termBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (t *termBuf) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.b.Len() < 4000 {
		t.b.Write(p)
	}
	return len(p), nil
}

func (t *termBuf) take() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := strings.TrimSpace(t.b.String())
	t.b.Reset()
	return s
}

func serve(args []string) {
	sa := parseServeArgs(args)
	root := envOr("LOC_ROOT", "workspace")
	storePath := envOr("LOC_STORE", "store.json")
	if err := os.MkdirAll(root, 0o755); err != nil {
		fatal(err)
	}
	out := &emitter{w: os.Stdout}

	layers := []Layer{loadLayer("harness", harnessDir()), loadLayer("project", projectDir(root))}
	versions := map[string]string{"harness": layers[0].Version(), "project": layers[1].Version()}

	eng, err := NewEngine(Config{
		Timeout: 60 * time.Second,
		MaxWait: time.Minute,
		Root:    root,
		QRoot:   root,
		Store:   storePath,
		VCS:     true,
		Chat:    true,
	}, func() (string, bool) { return "", false })
	if err != nil {
		fatal(err)
	}
	term := &termBuf{}
	eng.Out = term
	if err := loadPreludes(eng, layers...); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}

	system := buildPrompt(layers...) + vcsPrompt + chatPrompt
	if sa.appendPrompt != "" {
		system += "\n\nAbout the person and the place you serve (written for an agent with shell tools; you have none of those, only the JS globals above):\n" + sa.appendPrompt
	}
	start := func(resume string) (*Claude, error) {
		return StartClaudeOpts(ClaudeOpts{
			Model: sa.model, Effort: sa.effort, System: system,
			Persist: true, Resume: resume,
		})
	}
	cl, err := start(sa.resume)
	if err != nil {
		fatal(fmt.Errorf("start claude: %w", err))
	}
	defer func() { cl.Close() }()

	// One reader owns stdin: user messages queue up as tasks, interrupts
	// raise a flag the task loop checks between steps.
	tasks := make(chan string, 16)
	var stop atomic.Bool
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			var m struct {
				Type      string          `json:"type"`
				RequestID string          `json:"request_id"`
				Request   map[string]any  `json:"request"`
				Message   json.RawMessage `json:"message"`
			}
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			switch m.Type {
			case "user":
				if t := messageText(m.Message); t != "" {
					tasks <- t
				}
			case "control_request":
				if m.Request["subtype"] == "interrupt" {
					stop.Store(true)
				}
				out.emit(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype": "success", "request_id": m.RequestID,
					},
				})
			}
		}
		close(tasks)
	}()

	var costTotal float64
	for task := range tasks {
		stop.Store(false)
		term.take()
		started := time.Now()
		n := 0
		rec := runTask(cl, eng, task, TaskOpts{
			Steps: sa.steps,
			Quiet: true,
			Stop:  stop.Load,
			OnStep: func(code, feedback string, isErr bool) {
				n++
				id := fmt.Sprintf("js_%d_%d", started.UnixMilli(), n)
				content := []map[string]any{}
				if said := term.take(); said != "" {
					content = append(content, map[string]any{"type": "text", "text": said})
				}
				content = append(content, map[string]any{
					"type": "tool_use", "id": id, "name": "js",
					"input": map[string]any{"code": code},
				})
				out.emit(map[string]any{
					"type":       "assistant",
					"session_id": cl.SessionID,
					"message":    assistantMsg(cl, content),
				})
				out.emit(map[string]any{
					"type":       "user",
					"session_id": cl.SessionID,
					"message": map[string]any{"role": "user", "content": []map[string]any{{
						"type": "tool_result", "tool_use_id": id,
						"content": capText(feedback), "is_error": isErr,
					}}},
				})
			},
		}, versions)
		if err := saveRecord(root, rec); err != nil {
			fmt.Fprintln(os.Stderr, "journal:", err)
		}

		answer, isErr := "", false
		switch {
		case rec.Answer != nil:
			answer = *rec.Answer
		case rec.Failure == "stopped":
			answer = "Stopped."
		case strings.HasPrefix(rec.Failure, "claude:"):
			answer, isErr = rec.Failure, true
		default:
			answer = "I didn't finish: " + rec.Failure + "."
		}
		costTotal += rec.Usage.CostUSD
		out.emit(map[string]any{
			"type":       "assistant",
			"session_id": cl.SessionID,
			"message": assistantMsg(cl, []map[string]any{
				{"type": "text", "text": answer},
			}),
		})
		subtype := "success"
		if isErr {
			subtype = "error_during_execution"
		}
		out.emit(map[string]any{
			"type":           "result",
			"subtype":        subtype,
			"is_error":       isErr,
			"result":         answer,
			"session_id":     cl.SessionID,
			"num_turns":      max(rec.Turns, 1),
			"duration_ms":    time.Since(started).Milliseconds(),
			"total_cost_usd": costTotal,
			"usage": map[string]int{
				"input_tokens":                rec.Usage.In,
				"output_tokens":               rec.Usage.Out,
				"cache_read_input_tokens":     rec.Usage.CacheRead,
				"cache_creation_input_tokens": rec.Usage.CacheWrite,
			},
		})

		// A dead inner claude: start a fresh one on the same session.
		if isErr {
			sid := cl.SessionID
			cl.Close()
			if next, err := start(sid); err == nil {
				cl = next
				cl.SessionID = sid
			} else {
				fatal(fmt.Errorf("restart claude: %w", err))
			}
		}
	}
}

// assistantMsg is an assistant message carrying, like claude's own, the
// usage of the API call behind it: the inner claude's latest call.
func assistantMsg(cl *Claude, content []map[string]any) map[string]any {
	m := map[string]any{"role": "assistant", "content": content}
	if u := cl.LastCall(); u.In+u.CacheRead+u.CacheWrite > 0 {
		m["usage"] = map[string]int{
			"input_tokens":                u.In,
			"output_tokens":               u.Out,
			"cache_read_input_tokens":     u.CacheRead,
			"cache_creation_input_tokens": u.CacheWrite,
		}
	}
	return m
}

const chatPrompt = `

You serve a person over chat. Each chat message arrives as a TASK; the answer you pass to done() is your reply, sent as a chat message (plain text, short, markdown is fine). ask() doesn't work here: to ask something, call done() with the question; the reply comes as the next TASK. Your JS context and this conversation persist between messages.`

// messageText pulls the text out of a stream-json user message: content is
// either a string or a list of blocks.
func messageText(raw json.RawMessage) string {
	var m struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return strings.TrimSpace(s)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(m.Content, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "image":
			parts = append(parts, "[an image was attached; you can't see images]")
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
