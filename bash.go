package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The bash arm: loc's loop with the V8 context swapped for a shell. Every
// reply is a bash script, run in the workspace folder; its output is the
// next turn. Built as the control for the benchmark (`-bash`, bench.go):
// same model, same loop, only the language and the reach differ. Each
// script is a fresh bash, so state lives in files only.

const bashSystemPrompt = `You are connected to a bash shell on macOS. Every reply you write is executed verbatim as a bash script. Reply with bash ONLY: no prose, no markdown, no code fences.

The working directory is the task's workspace folder; every script starts there in a fresh bash process, so shell variables do not survive between replies: keep state in files.

After each script runs you get back its OUTPUT (stdout and stderr together, clipped if very long) and EXIT code. Use it to continue. Keep scripts small and iterative. A script may run at most 60 seconds.

When the task is complete, run:  finish "your final answer"
finish ends the task; its argument is shown to the user.`

const bashTimeout = 60 * time.Second

// runBashTask drives one task in the bash arm, like runTask does in V8.
func runBashTask(cl *Claude, dir, task string, o TaskOpts) *Record {
	rec := &Record{Time: time.Now().Format(time.RFC3339), Task: task}
	start := time.Now()
	defer func() { rec.Seconds = time.Since(start).Seconds() }()

	abs, err := filepath.Abs(dir)
	if err != nil {
		rec.Failure = err.Error()
		return rec
	}
	finishFile := filepath.Join(os.TempDir(), fmt.Sprintf("loc-finish-%d", os.Getpid()))
	os.Remove(finishFile)
	defer os.Remove(finishFile)

	prompt := "TASK: " + task
	if !o.Quiet {
		o.UI.task(task)
	}
	for i := 0; i < o.Steps; i++ {
		reply, turn, err := cl.Ask(prompt)
		rec.Turns++
		rec.Usage.Add(turn)
		if err != nil {
			rec.Failure = "claude: " + err.Error()
			return rec
		}
		code := stripFences(reply)
		if !o.Quiet {
			o.UI.step(i+1, o.Steps)
			o.UI.block(cYellow, "bash", code)
		}

		out, exit := runBash(abs, finishFile, code)
		fb := fmt.Sprintf("OUTPUT:\n%s\nEXIT: %d", out, exit)
		rec.Steps = append(rec.Steps, Step{Code: code, Feedback: fb, Error: exit != 0})
		if !o.Quiet {
			o.UI.block(cGray, "out", fmt.Sprintf("%s\n[exit %d]", out, exit))
		}

		if b, err := os.ReadFile(finishFile); err == nil {
			ans := string(b)
			rec.Answer, rec.Finished = &ans, true
			if o.UI != nil {
				o.UI.answer(ans)
			}
			return rec
		}
		prompt = fb
	}
	rec.Failure = fmt.Sprintf("gave up after %d steps", o.Steps)
	return rec
}

// runBash runs one script with finish() defined, in dir, under the timeout.
func runBash(dir, finishFile, code string) (string, int) {
	ctx, cancel := context.WithTimeout(context.Background(), bashTimeout)
	defer cancel()
	script := `finish() { printf '%s' "$*" > "$LOC_FINISH"; exit 0; }` + "\n" + code + "\n"
	cmd := exec.CommandContext(ctx, "bash", "-s")
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = append(os.Environ(), "LOC_FINISH="+finishFile)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	exit := 0
	if ctx.Err() == context.DeadlineExceeded {
		buf.WriteString("\n[killed: 60s limit]")
		exit = 124
	} else if ee, ok := err.(*exec.ExitError); ok {
		exit = ee.ExitCode()
	} else if err != nil {
		buf.WriteString("\n" + err.Error())
		exit = 1
	}
	return clip(buf.String(), 20000), exit
}
