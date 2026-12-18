package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
)

const systemPrompt = `You are connected to a persistent JavaScript (V8) context. It is NOT Node and NOT a browser: no require, no DOM, no process.

Every reply you write is executed verbatim as a JavaScript script in that context. Reply with JavaScript ONLY: no prose, no markdown, no code fences.

State persists between replies: top-level var/function declarations and globalThis properties survive. (Prefer globalThis.x = ... or var; top-level let/const persist too but cannot be redeclared.) The context is lost when the process restarts; use store for anything that must survive.

Globals:
  console.log(...args)          output is returned to you
  done(answer)                  call when the user's task is finished; answer is shown to the user

  fs.read(path, {from, to, numbers}?) -> string   files live in a workspace folder; paths are relative
                                to it. from/to: only those lines (1-based, inclusive); numbers: "N\t" prefixes
  fs.write(path, text)          creates parent folders; .go files are gofmt'ed (if one doesn't parse it is
                                written as is and the call returns {gofmt: error})
  fs.edit(path, old, new, {all}?) -> {replaced}   replaces exact text; throws if old isn't there, or is
                                there more than once without all. Read the lines first; copy them exactly
  fs.grep(pattern, dir?, {glob, ignoreCase, max}?) -> [{path, line, text}]   Go regexp over the files
                                under dir (default: workspace); skips .git, node_modules, binaries
  fs.list(dir?) -> [{name, dir, size}]
  fs.request(path, why) -> bool asks the human for a folder outside the workspace;
                                once granted, use absolute paths (or ~/...) inside it

  fetch(url, {method, headers, body}?) -> Promise<{status, ok, headers, body, json(), text()}>
                                like the web's fetch: many requests run at once, e.g.
                                Promise.all(urls.map(u => fetch(u).then(r => r.json())))
                                Top-level await is NOT available: end the script with the
                                promise, or wrap in (async () => { ... })(); assign to
                                globalThis to keep results for later scripts.
  fetchSync(url, opts?) -> {status, headers, body}   one blocking request, no promise

  exec(cmd, {timeout, cwd}?) -> {code, stdout, stderr}   runs cmd with bash -c in the
                                workspace (blocks; default timeout 60s, max 10min)
                                exec is for builds, tests, running programs and git. Reading, searching and
                                editing files is fs.* only: cat/head/tail/sed/awk/grep/perl/tee, gofmt -w and
                                > file redirects are refused (filtering a command's output, | grep or | tail, is fine).
  exec.request(why) -> bool     asks the human to allow shell file tools for this project; only when fs.*
                                truly can't do the job

  store.get(key) -> value | undefined     JSON values saved to disk, survive restarts
  store.set(key, value)                   store.set(key, undefined) deletes
  store.delete(key)
  store.keys() -> [key]

  sleep(ms)                     blocks (max 60000)
  setTimeout(fn, ms) / clearTimeout(id)   the script's event loop waits for pending timers
  term.write(text)              streams text to the human's terminal immediately (no newline added); use for live output, progress and animation. Claude does not see it. console.log is buffered and only returned to you.
  term.scroll()                 pushes the screen into scrollback and leaves it blank (clear without erasing history)
  term.size() -> {cols, rows}
  ask(question, options?, {multi}?) -> string | [string]   asks the human and returns their answer; use only when you truly cannot go on without it.
                                options: 2-9 strings or {label, description} make it a choice (recommended first);
                                returns the picked label or typed text ("" if skipped); with {multi:true} an array of labels
  later(question, why?) -> string   saves a question for the human to answer some other time (one is shown at a calm moment, never a barrage); prefer it to ask() when you can proceed with a sensible default. Answers come back as lessons.

Host functions throw on failure; use try/catch where useful. Promises returned as the last expression are awaited.

After each script runs you get back LOG (console output), RESULT (value of the last expression, JSON) or ERROR. Use it to continue. Keep scripts small and iterative. When the task is complete, call done(...) with the final answer.`

// Claude is one long-lived headless Claude Code process (subscription auth).
type Claude struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Scanner

	lastTotal float64 // total_cost_usd is cumulative per process

	// SessionID is the claude session, once the first event names it. Only
	// meaningful when the process persists its session (serve mode).
	SessionID string

	// live is the usage of the Ask in flight, per API message, read from
	// assistant events as they stream: a task ended by finish() is over
	// before claude's own result (with its cost) arrives.
	mu     sync.Mutex
	live   map[string]Turn
	liveID string // the API call streaming now
	// tail is closed when an abandoned Ask (its task ended by finish())
	// has returned; the next Ask waits for it, Close kills it.
	tail chan struct{}
}

// Live is the in-flight Ask's usage so far, cost estimated at Opus prices,
// NumTurns = API calls made.
func (c *Claude) Live() Turn {
	c.mu.Lock()
	defer c.mu.Unlock()
	var t Turn
	for _, u := range c.live {
		t.Add(u)
		t.NumTurns++
	}
	t.CostUSD = float64(t.In)*pIn + float64(t.Out)*pOut + float64(t.CacheRead)*pRead + float64(t.CacheWrite)*pWrite
	return t
}

// LastCall is the usage of the most recent API call: its input fields
// together are the context the model was just sent.
func (c *Claude) LastCall() Turn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.live[c.liveID]
}

// Abandon marks the Ask in flight as no longer wanted: ended is closed
// when it returns.
func (c *Claude) Abandon(ended chan struct{}) { c.tail = ended }

// settle waits for an abandoned Ask to finish before a new one starts.
func (c *Claude) settle() {
	if c.tail != nil {
		<-c.tail
		c.tail = nil
	}
}

// Turn is what one Claude reply cost. CostUSD is Claude Code's API-price
// estimate; on the subscription nothing is billed per token.
type Turn struct {
	CostUSD    float64 `json:"cost_usd"`
	In         int     `json:"in"`
	Out        int     `json:"out"`
	CacheRead  int     `json:"cache_read"`
	CacheWrite int     `json:"cache_write"`
	Ms         int     `json:"ms"`
	NumTurns   int     `json:"num_turns,omitempty"` // model turns inside one Ask (tool mode)
}

func (t *Turn) Add(o Turn) {
	t.CostUSD += o.CostUSD
	t.In += o.In
	t.Out += o.Out
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
	t.Ms += o.Ms
	t.NumTurns += o.NumTurns
}

// Tokens counts everything the model read or wrote.
func (t Turn) Tokens() int { return t.In + t.Out + t.CacheRead + t.CacheWrite }

func StartClaude(model, system string) (*Claude, error) {
	return StartClaudeOpts(ClaudeOpts{Model: model, System: system})
}

// ClaudeOpts configures the headless claude process.
type ClaudeOpts struct {
	Model  string
	Effort string
	System string
	// Persist keeps the session on disk so it can be resumed later; Resume
	// is the session to continue. Both are for serve mode.
	Persist bool
	Resume  string
	// MCPConfig and Allowed give the model one MCP tool (tool mode).
	MCPConfig string
	Allowed   string
}

func StartClaudeOpts(o ClaudeOpts) (*Claude, error) {
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--tools", "",
		"--system-prompt", o.System,
		"--setting-sources", "",
		"--strict-mcp-config",
	}
	if o.MCPConfig != "" {
		args = append(args, "--mcp-config", o.MCPConfig, "--allowedTools", o.Allowed)
		// Token-level events carry each API call's final usage (the
		// assistant events only have its start), which Live() needs when a
		// task ends by finish() before claude's result arrives.
		args = append(args, "--include-partial-messages")
	}
	if !o.Persist {
		args = append(args, "--no-session-persistence")
	}
	if o.Resume != "" {
		args = append(args, "--resume", o.Resume)
	}
	if o.Model != "" {
		args = append(args, "--model", o.Model)
	}
	if o.Effort != "" {
		args = append(args, "--effort", o.Effort)
	}
	cmd := exec.Command("claude", args...)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	return &Claude{cmd: cmd, in: in, out: sc}, nil
}

// Ask sends one user turn and returns Claude's final text for that turn.
func (c *Claude) Ask(text string) (string, Turn, error) {
	var t Turn
	c.mu.Lock()
	c.live = map[string]Turn{}
	c.mu.Unlock()
	msg := map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": text},
	}
	b, _ := json.Marshal(msg)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		return "", t, err
	}
	for c.out.Scan() {
		var ev struct {
			Type    string  `json:"type"`
			Subtype string  `json:"subtype"`
			Session string  `json:"session_id"`
			Result  string  `json:"result"`
			IsError bool    `json:"is_error"`
			Total   float64 `json:"total_cost_usd"`
			Ms      int     `json:"duration_ms"`
			Turns   int     `json:"num_turns"`
			Usage   struct {
				In         int `json:"input_tokens"`
				Out        int `json:"output_tokens"`
				CacheRead  int `json:"cache_read_input_tokens"`
				CacheWrite int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
			Event struct {
				Type    string `json:"type"`
				Message struct {
					ID string `json:"id"`
				} `json:"message"`
				Usage struct {
					In         int `json:"input_tokens"`
					Out        int `json:"output_tokens"`
					CacheRead  int `json:"cache_read_input_tokens"`
					CacheWrite int `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"event"`
			Message struct {
				ID    string `json:"id"`
				Usage struct {
					In         int `json:"input_tokens"`
					Out        int `json:"output_tokens"`
					CacheRead  int `json:"cache_read_input_tokens"`
					CacheWrite int `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(c.out.Bytes(), &ev) != nil {
			continue
		}
		switch {
		case ev.Type == "assistant" && ev.Message.ID != "":
			u := ev.Message.Usage
			c.mu.Lock()
			if old, ok := c.live[ev.Message.ID]; !ok || old.Out < u.Out {
				c.live[ev.Message.ID] = Turn{In: u.In, Out: u.Out, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}
			}
			c.liveID = ev.Message.ID
			c.mu.Unlock()
		case ev.Type == "stream_event" && ev.Event.Type == "message_start":
			c.mu.Lock()
			c.liveID = ev.Event.Message.ID
			c.mu.Unlock()
		case ev.Type == "stream_event" && ev.Event.Type == "message_delta" && c.liveID != "":
			// message_delta usage is cumulative for the call; input fields
			// may be absent (0), so keep what message_start/assistant said.
			u := ev.Event.Usage
			c.mu.Lock()
			t := c.live[c.liveID]
			t.Out = max(t.Out, u.Out)
			t.In, t.CacheRead, t.CacheWrite = max(t.In, u.In), max(t.CacheRead, u.CacheRead), max(t.CacheWrite, u.CacheWrite)
			c.live[c.liveID] = t
			c.mu.Unlock()
		}
		if ev.Session != "" {
			c.SessionID = ev.Session
		}
		if ev.Type == "result" {
			t = Turn{
				In: ev.Usage.In, Out: ev.Usage.Out,
				CacheRead: ev.Usage.CacheRead, CacheWrite: ev.Usage.CacheWrite,
				Ms: ev.Ms, NumTurns: ev.Turns,
			}
			if ev.Total >= c.lastTotal {
				t.CostUSD = ev.Total - c.lastTotal
			} else {
				t.CostUSD = ev.Total
			}
			c.lastTotal = ev.Total
			if ev.IsError {
				return "", t, fmt.Errorf("claude: %s %s", ev.Subtype, ev.Result)
			}
			return ev.Result, t, nil
		}
	}
	if err := c.out.Err(); err != nil {
		return "", t, err
	}
	return "", t, io.EOF
}

func (c *Claude) Close() {
	if c.tail != nil {
		select {
		case <-c.tail:
		default: // a turn nobody wants any more: don't wait for (or pay) it
			c.cmd.Process.Kill()
		}
	}
	c.in.Close()
	c.cmd.Wait()
}

// stripFences tolerates a reply wrapped in ```js ... ``` despite instructions.
func stripFences(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if i := strings.Index(s, "\n"); i >= 0 {
			s = s[i+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	return strings.TrimSpace(s)
}
