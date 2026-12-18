package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Engine mode (-engine): loc's V8 context as a service for another agent
// (blocks), which owns the model loop and the GUI and serves the js tool.
// JSON lines on stdin/stdout:
//
//	in:  {"code": "..."}
//	out: {"feedback": "LOG/RESULT/ERROR text", "error": bool, "finished": bool, "answer": "...", "started": [job ids]}
//
// Besides the answer to a request, loc may write an event line at any time,
// also between scripts: {"event":{"type":"job", ...JobEvent}} when a
// background job ends and no script saw it end. The host should wake the
// model with it (see jobs.go). And {"event":{"type":"job_state", ...}} on
// every job start and end, with its pid (= process group) and log file,
// for a host UI that lists jobs, shows their output and stops them.
//
// One process is one persistent context; it ends when stdin closes. The
// human is in the GUI, not at this terminal: with -approve, ask() goes to
// the host as a request (see below); without, it throws (Chat). And
// anything else written to stdout goes to stderr instead.
//
// -prompt prints the system prompt the model should get with the tool
// (tool-mode prompt plus learned layers, plus git docs with -git).

type engineReq struct {
	Code string `json:"code"`
}

type engineResp struct {
	Feedback string `json:"feedback"`
	Error    bool   `json:"error"`
	Finished bool   `json:"finished,omitempty"`
	Answer   string `json:"answer,omitempty"`
	Started  []int  `json:"started,omitempty"` // background jobs the script started
}

func engineMode(root, store string, timeout, maxWait time.Duration, vcs, approve bool) error {
	out := bufio.NewWriter(os.Stdout)
	os.Stdout = os.Stderr // term.write & co. must not corrupt the protocol
	var outMu sync.Mutex  // job events are written from other goroutines
	enc := json.NewEncoder(out)
	send := func(v any) {
		outMu.Lock()
		enc.Encode(v)
		out.Flush()
		outMu.Unlock()
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 64<<20)

	// -approve: fs.request() sends {"request":{"type":"path","path","why"}}
	// mid-script and waits for one line {"grant":"always"|"once"|"deny"}.
	// It also sends ask() questions as {"request":{"type":"ask",...AskReq}}
	// and waits for one line {"answer":{"choices","text","dismissed"}}.
	var approver Approver
	var asker Asker
	if approve {
		asker = func(q AskReq) (AskReply, bool) {
			send(map[string]any{"request": struct {
				Type string `json:"type"`
				AskReq
			}{"ask", q}})
			if !sc.Scan() {
				return AskReply{}, false
			}
			var r struct {
				Answer *AskReply `json:"answer"`
			}
			if json.Unmarshal(sc.Bytes(), &r) != nil || r.Answer == nil {
				return AskReply{Dismissed: true}, true
			}
			return *r.Answer, true
		}
		approver = func(path, why string) string {
			send(map[string]any{"request": map[string]string{"type": "path", "path": path, "why": why}})
			if !sc.Scan() {
				return ""
			}
			var r struct {
				Grant string `json:"grant"`
			}
			if json.Unmarshal(sc.Bytes(), &r) != nil {
				return ""
			}
			if r.Grant == "always" || r.Grant == "once" {
				return r.Grant
			}
			return ""
		}
	}

	layers := []Layer{loadLayer("harness", harnessDir()), loadLayer("project", projectDir(root))}
	eng, err := NewEngine(Config{
		Timeout: timeout, MaxWait: maxWait,
		Root: root, QRoot: root, Store: store,
		VCS: vcs, Chat: true, Approve: approver, Ask: asker,
		OnJob: func(ev JobEvent) {
			send(map[string]any{"event": struct {
				Type string `json:"type"`
				JobEvent
			}{"job", ev}})
		},
		OnJobState: func(ev JobEvent) {
			send(map[string]any{"event": struct {
				Type string `json:"type"`
				JobEvent
			}{"job_state", ev}})
		},
	}, func() (string, bool) { return "", false })
	if err != nil {
		return err
	}
	if err := loadPreludes(eng, layers...); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}
	// Background jobs die with the context: when stdin closes, or when the
	// host stops loc with a signal.
	defer eng.jobs.cleanup()
	defer eng.jobs.killAll()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		<-sig
		eng.jobs.killAll()
		eng.jobs.cleanup()
		os.Exit(1)
	}()
	run := jsRunner(eng)
	for sc.Scan() {
		var req engineReq
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			send(engineResp{Feedback: "ERROR: bad request: " + err.Error(), Error: true})
			continue
		}
		fb, isErr, fin := run(req.Code)
		resp := engineResp{Feedback: fb, Error: isErr, Started: eng.jobs.started()}
		if fin != nil && !isErr {
			resp.Finished, resp.Answer = true, strings.TrimSpace(*fin)
		}
		send(resp)
	}
	return sc.Err()
}

// engineToolPrompt is the prompt -prompt prints.
func engineToolPrompt(root string, vcs bool) string {
	layers := []Layer{loadLayer("harness", harnessDir()), loadLayer("project", projectDir(root))}
	p := buildPromptFrom(jsToolPrompt, layers...) + jobsWakeNote
	if vcs {
		p += vcsPrompt
	}
	return p
}
