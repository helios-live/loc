package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Tool mode (-tool): the model acts through ONE real tool instead of
// replying with code. Its script goes in the tool call's input; its plain
// text is only talk, and the final text (a reply with no tool call) is the
// answer. A model trained on tool calls stops and waits after each one, so
// it never invents a tool or imagines a result (the failure seen when the
// reply itself is the code).
//
// The tool is served by a tiny MCP server over HTTP inside this process;
// claude is told about it with --mcp-config and may use nothing else. Each
// call is handed to the goroutine that owns the engine, run there, and the
// outcome goes back as the tool result.

const jsToolPrompt = `You act on the world only through the js tool: each call runs a JavaScript script in a persistent V8 context and returns what it printed and its result. It is NOT Node and NOT a browser: no require, no DOM, no process.

State persists between calls: top-level var/function declarations and globalThis properties survive. (Prefer globalThis.x = ... or var; top-level let/const persist too but cannot be redeclared.) The context is lost when the process restarts; use store for anything that must survive.

Globals:
  console.log(...args)          output is returned to you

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
  exec(cmd, {background: true, cwd}?) -> {id, pid}   starts cmd as a background job and returns
                                at once (servers, watchers, long builds; no timeout). It outlives
                                the script; check it with jobs.*:
  jobs.list() -> [{id, cmd, state, code?, seconds}]   state: running | exited | killed
  jobs.output(id, {all}?) -> {id, cmd, state, code?, seconds, output}   stdout+stderr since the
                                last check (all: everything kept)
  jobs.wait(id, ms?) -> Promise<same as output>   when the job ends or after ms (default and max 10min)
  jobs.kill(id) -> bool         stops it and its children

  store.get(key) -> value | undefined     JSON values saved to disk, survive restarts
  store.set(key, value)                   store.set(key, undefined) deletes
  store.delete(key)
  store.keys() -> [key]

  sleep(ms)                     blocks (max 60000)
  setTimeout(fn, ms) / clearTimeout(id)   the script's event loop waits for pending timers
  term.write(text)              streams text to the human's terminal immediately; you don't see it
  term.scroll() / term.size() -> {cols, rows}
  ask(question, options?, {multi}?) -> string | [string]   asks the human and waits; use only when you truly cannot go on without it.
                                options: 2-9 strings or {label, description} make it a choice (recommended first);
                                returns the picked label or typed text ("" if skipped); with {multi:true} an array of labels
  later(question, why?) -> string   saves a question for the human for some other time; prefer it to ask() when a sensible default exists

Host functions throw on failure; use try/catch where useful. Promises returned as the last expression are awaited.

  finish(answer)                ends the task: answer is the final answer, delivered at once

Each call returns LOG (console output), RESULT (value of the last expression, JSON) or ERROR. You know nothing about files or data until a call has shown it to you. Keep scripts small and iterative.

Every extra call is a full model turn (seconds). Aim to finish in ONE call: write the script so it does the whole job, checks its own input defensively (formats, bad rows, missing fields) and ends with finish(answer) — e.g. (async () => { ...; finish(total) })(). The task ends right there and you never see the output. If the script hits something it can't handle it should throw or not call finish; then you see the result and continue. Look first only when you can't write the job without seeing the data. Without finish, reply with the final answer as plain text and no tool call.`

// jobsWakeNote is added to the prompt of hosts that wake the model when a
// background job ends (engine mode: blocks).
const jobsWakeNote = `

When a background job ends and no script saw it end, you get a message saying so with the end of its output, even after your turn is over. So don't poll or sleep on a long job: start it, go on with other work or end your turn, and pick it up when that message arrives.`

const bashToolPrompt = `You act on the world only through the bash tool: each call runs a bash script on macOS in the task's workspace folder and returns its output (stdout and stderr together) and exit code.

Every call is a fresh bash process starting in the workspace folder, so shell variables do not survive between calls: keep state in files. A script may run at most 60 seconds.

You know nothing about files or data until a call has shown it to you. Keep scripts small and iterative.

A script can end the task with: finish <answer> (a shell function; it exits the script). Every extra call is a full model turn (seconds), so aim to finish in ONE call: do the whole job defensively and end with finish <answer>; the task ends right there. If something goes wrong the script should exit non-zero instead; then you see the output and continue. Without finish, reply with the final answer as plain text and no tool call.`

// toolCall is one tools/call waiting to be run by the engine's goroutine.
type toolCall struct {
	name  string
	code  string
	reply chan toolOut
}

type toolOut struct {
	text  string
	isErr bool
}

// ToolServer is the in-process MCP server offering one tool.
type ToolServer struct {
	Tool  string // "js" or "bash"
	URL   string
	calls chan toolCall
	srv   *http.Server
}

func StartToolServer(tool string) (*ToolServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &ToolServer{Tool: tool, calls: make(chan toolCall)}
	s.URL = fmt.Sprintf("http://%s/mcp", ln.Addr())
	s.srv = &http.Server{Handler: http.HandlerFunc(s.handle)}
	go s.srv.Serve(ln)
	return s, nil
}

func (s *ToolServer) Close() { s.srv.Close() }

// MCPConfig is the --mcp-config JSON naming this server.
func (s *ToolServer) MCPConfig() string {
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"loc": map[string]any{"type": "http", "url": s.URL},
	}})
	return string(b)
}

// ToolName is how claude names the tool (and what --allowedTools takes).
func (s *ToolServer) ToolName() string { return "mcp__loc__" + s.Tool }

func (s *ToolServer) toolDef() map[string]any {
	desc, field, what := "Run a JavaScript script in the persistent V8 context. Returns LOG, RESULT or ERROR.", "code", "JavaScript source"
	if s.Tool == "bash" {
		desc, field, what = "Run a bash script in the workspace folder. Returns its output and exit code.", "script", "bash script"
	}
	return map[string]any{
		"name":        s.Tool,
		"description": desc,
		"inputSchema": map[string]any{
			"type":       "object",
			"properties": map[string]any{field: map[string]any{"type": "string", "description": what}},
			"required":   []string{field},
		},
	}
}

// handle speaks just enough MCP (streamable HTTP, JSON responses).
func (s *ToolServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed) // no server-initiated stream
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(body, &req) != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if len(req.ID) == 0 { // a notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	var rpcErr map[string]any
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		result = map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "loc", "version": "1"},
		}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": []any{s.toolDef()}}
	case "tools/call":
		var p struct {
			Name string            `json:"name"`
			Args map[string]string `json:"arguments"`
		}
		json.Unmarshal(req.Params, &p)
		code := p.Args["code"]
		if s.Tool == "bash" {
			code = p.Args["script"]
		}
		c := toolCall{name: p.Name, code: code, reply: make(chan toolOut, 1)}
		s.calls <- c
		out := <-c.reply
		result = map[string]any{
			"content": []any{map[string]any{"type": "text", "text": out.text}},
			"isError": out.isErr,
		}
	default:
		rpcErr = map[string]any{"code": -32601, "message": "method not found: " + req.Method}
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// runToolTask drives one task in tool mode: one user turn, during which
// every tool call is run here; the turn's final text is the answer.
// run executes one call's code and returns the feedback text.
func runToolTask(cl *Claude, srv *ToolServer, task string, o TaskOpts, versions map[string]string,
	run func(code string) (string, bool, *string)) *Record {
	rec := &Record{Time: time.Now().Format(time.RFC3339), Task: task, Versions: versions}
	start := time.Now()
	defer func() { rec.Seconds = time.Since(start).Seconds() }()
	if !o.Quiet {
		o.UI.task(task)
	}

	type answer struct {
		text string
		turn Turn
		err  error
	}
	cl.settle() // an earlier task's abandoned turn
	done := make(chan answer, 1)
	ended := make(chan struct{})
	go func() {
		t, turn, err := cl.Ask("TASK: " + task)
		done <- answer{t, turn, err}
		close(ended)
	}()

	label := "js"
	if srv.Tool == "bash" {
		label = "bash"
	}
	for {
		select {
		case c := <-srv.calls:
			if len(rec.Steps) >= o.Steps {
				c.reply <- toolOut{fmt.Sprintf("Step limit (%d calls) reached: no more calls run. Reply now with your final answer as plain text.", o.Steps), true}
				continue
			}
			if !o.Quiet {
				o.UI.step(len(rec.Steps)+1, o.Steps)
				o.UI.block(cYellow, label, c.code)
			}
			fb, isErr, fin := run(c.code)
			rec.Steps = append(rec.Steps, Step{Code: c.code, Feedback: fb, Error: isErr})
			if o.OnStep != nil {
				o.OnStep(c.code, fb, isErr)
			}
			if !o.Quiet {
				col := cGray
				if isErr {
					col = cRed
				}
				o.UI.block(col, "out", fb)
			}
			if fin != nil && !isErr {
				// finish(): the answer is in hand, so the task is over now.
				// Claude's turn goes on without us (it is told to just say
				// ok); its usage so far is what this task cost.
				c.reply <- toolOut{fb + "\nFINISHED: the answer was delivered and the task is over. Reply with just: ok", false}
				cl.Abandon(ended)
				live := cl.Live()
				rec.Usage.Add(live)
				rec.Turns = max(live.NumTurns, 1)
				ans := strings.TrimSpace(*fin)
				rec.Answer, rec.Finished = &ans, true
				if o.UI != nil {
					o.UI.answer(ans)
				}
				return rec
			}
			c.reply <- toolOut{fb, isErr}
		case a := <-done:
			rec.Usage.Add(a.turn)
			rec.Turns = max(a.turn.NumTurns, 1)
			if a.err != nil {
				rec.Failure = "claude: " + a.err.Error()
				return rec
			}
			ans := strings.TrimSpace(a.text)
			rec.Answer, rec.Finished = &ans, true
			if o.UI != nil {
				o.UI.answer(ans)
			}
			return rec
		}
	}
}

// jsRunner runs tool-mode code in the engine and formats the feedback the
// way the reply-is-code loop does.
func jsRunner(eng *Engine) func(string) (string, bool, *string) {
	return func(code string) (string, bool, *string) {
		eng.done = nil
		res, err := eng.Run(code)
		var fb strings.Builder
		if len(eng.logs) > 0 {
			fb.WriteString("LOG:\n" + strings.Join(eng.logs, "\n") + "\n")
		}
		if err != nil {
			fb.WriteString("ERROR: " + err.Error())
		} else {
			fb.WriteString("RESULT: " + res)
		}
		return fb.String(), err != nil, eng.done
	}
}

// bashRunner runs tool-mode scripts in dir, like the bash arm does.
func bashRunner(dir string) func(string) (string, bool, *string) {
	abs, _ := filepath.Abs(dir)
	return func(code string) (string, bool, *string) {
		f := filepath.Join(os.TempDir(), fmt.Sprintf("loc-finish-%d", os.Getpid()))
		os.Remove(f)
		out, exit := runBash(abs, f, code)
		var fin *string
		if b, err := os.ReadFile(f); err == nil {
			s := string(b)
			fin = &s
		}
		os.Remove(f)
		return fmt.Sprintf("OUTPUT:\n%s\nEXIT: %d", out, exit), exit != 0, fin
	}
}
