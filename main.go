// life of code — Claude Code (headless, on your subscription) talks to a
// long-lived V8 context. Every reply Claude gives is JavaScript; Go runs it
// in the same isolate/context and feeds the result back as the next turn.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

func main() {
	// Started the way metatron starts claude: be its model process.
	if isServeArgs(os.Args[1:]) {
		serve(os.Args[1:])
		return
	}
	model := flag.String("model", "", "Claude model (default: Claude Code's default)")
	steps := flag.Int("steps", 20, "max scripts per task")
	timeout := flag.Duration("timeout", 60*time.Second, "max JS run time per script (host calls excluded)")
	maxWait := flag.Duration("wait", time.Minute, "max time a script may wait on timers")
	root := flag.String("root", "workspace", "folder fs.* is confined to")
	storePath := flag.String("store", "store.json", "file backing store.*")
	quiet := flag.Bool("q", false, "don't echo scripts and results")
	eval := flag.String("eval", "", "run this JS directly (no Claude) and exit")
	sleep := flag.Bool("sleep", false, "dream: replay past tasks with candidate lessons/preludes, keep what wins")
	force := flag.Bool("force", false, "sleep: also dream over journals a past sleep already processed")
	tries := flag.Int("tries", 3, "sleep: candidate changes to try")
	maxTests := flag.Int("tests", 5, "sleep: max journal tasks to replay")
	par := flag.Int("par", 3, "sleep: tests run at once")
	reps := flag.Int("reps", 2, "sleep: runs per test (a test passes only if every run does)")
	undoScope := flag.String("undo", "", "restore the harness or project layer to before its last kept change")
	askEvery := flag.Duration("askevery", 4*time.Hour, "REPL: show a saved question no more often than this")
	vcs := flag.Bool("git", false, "give the agent git() and gitea() (Gitea at git.helios.live)")
	toolMode := flag.Bool("tool", false, "act through one real tool call (js, or bash with -bash) instead of replying with code")
	bashArm := flag.Bool("bash", false, "control arm: replies are bash scripts run in -root, not JS (see bench)")
	bench := flag.String("bench", "", "benchmark: run the tasks in this folder's tasks/*.json on each -arms, write a report")
	trusted := flag.String("trusted", "", "bench: a folder Claude Code already trusts, for the cc-code arm's sandboxes")
	arms := flag.String("arms", "cc,loc,bash", "bench: arms to run: cc (plain Claude Code), cc-code (its code mode), loc, bash, loc-tool, bash-tool")
	engine := flag.Bool("engine", false, "serve the JS context as JSON lines on stdin/stdout for another agent (blocks); see enginemode.go")
	approve := flag.Bool("approve", false, "engine: fs.request() asks the host for path grants over the protocol")
	printPrompt := flag.Bool("prompt", false, "print the js tool's system prompt (for -engine hosts) and exit")
	idle := flag.Duration("idle", 10*time.Minute, "REPL: sleep after this long idle, if tasks ran since the last sleep (0 = never)")
	flag.Parse()

	if err := os.MkdirAll(*root, 0o755); err != nil {
		fatal(err)
	}
	ui := newUI()
	dreamOpts := DreamOpts{
		Model: *model, Root: *root, Store: *storePath, Steps: *steps,
		Timeout: *timeout, MaxWait: *maxWait,
		Tries: *tries, MaxTests: *maxTests, Par: *par, Reps: *reps, UI: ui,
	}

	switch {
	case *printPrompt:
		fmt.Print(engineToolPrompt(*root, *vcs))
		return
	case *engine:
		if err := engineMode(*root, *storePath, *timeout, *maxWait, *vcs, *approve); err != nil {
			fatal(err)
		}
		return
	case *bench != "":
		if err := runBench(BenchOpts{Dir: *bench, Arms: strings.Split(*arms, ","), Model: *model,
			Steps: *steps, Reps: *reps, Par: *par, UI: ui, Trusted: *trusted}); err != nil {
			fatal(err)
		}
		return
	case *undoScope != "":
		if err := undo(*undoScope, *root); err != nil {
			fatal(err)
		}
		return
	case *sleep:
		dreamOpts.Force = *force
		if _, err := sleepPhase(dreamOpts); err == ErrNothingNew {
			fmt.Println(err)
		} else if err != nil {
			fatal(err)
		}
		return
	}

	layers := []Layer{loadLayer("harness", harnessDir()), loadLayer("project", projectDir(*root))}
	versions := map[string]string{"harness": layers[0].Version(), "project": layers[1].Version()}

	// One reader owns stdin; the REPL and ask() both take lines from it, and
	// a waiting line is what wakes a sleep.
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	readLine := func() (string, bool) {
		l, ok := <-lines
		return l, ok
	}

	eng, err := NewEngine(Config{
		Timeout: *timeout,
		MaxWait: *maxWait,
		Root:    *root,
		QRoot:   *root,
		Store:   *storePath,
		VCS:     *vcs,
	}, readLine)
	if err != nil {
		fatal(err)
	}
	if err := loadPreludes(eng, layers...); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}
	base := systemPrompt
	if *toolMode {
		base = jsToolPrompt
	}
	sysPrompt := func(ls ...Layer) string {
		if *vcs {
			return buildPromptFrom(base, ls...) + vcsPrompt
		}
		return buildPromptFrom(base, ls...)
	}
	if *eval != "" {
		res, err := eng.Run(*eval)
		for _, l := range eng.logs {
			fmt.Println(l)
		}
		if err != nil {
			fatal(err)
		}
		fmt.Println(res)
		return
	}
	prompt0 := sysPrompt(layers...)
	if *bashArm {
		prompt0 = bashSystemPrompt
		if *toolMode {
			prompt0 = bashToolPrompt
		}
	}
	copts := ClaudeOpts{Model: *model, System: prompt0}
	var tools *ToolServer
	if *toolMode {
		name := "js"
		if *bashArm {
			name = "bash"
		}
		if tools, err = StartToolServer(name); err != nil {
			fatal(err)
		}
		defer tools.Close()
		copts.MCPConfig, copts.Allowed = tools.MCPConfig(), tools.ToolName()
	}
	cl, err := StartClaudeOpts(copts)
	if err != nil {
		fatal(fmt.Errorf("start claude: %w", err))
	}
	defer func() { cl.Close() }()

	task := func(t string) {
		var rec *Record
		if *toolMode {
			run := jsRunner(eng)
			if *bashArm {
				run = bashRunner(*root)
			}
			rec = runToolTask(cl, tools, t, TaskOpts{Steps: *steps, Quiet: *quiet, UI: ui}, versions, run)
		} else if *bashArm {
			rec = runBashTask(cl, *root, t, TaskOpts{Steps: *steps, Quiet: *quiet, UI: ui})
		} else {
			rec = runTask(cl, eng, t, TaskOpts{Steps: *steps, Quiet: *quiet, UI: ui}, versions)
		}
		fmt.Println(ui.paint(cGray, "· "+rec.Summary()))
		if err := saveRecord(*root, rec); err != nil {
			fmt.Fprintln(os.Stderr, "journal:", err)
		}
	}

	// One task from args, or a REPL on stdin. The V8 context lives across tasks.
	if flag.NArg() > 0 {
		task(strings.Join(flag.Args(), " "))
		return
	}

	// dream sleeps over work done since the last sleep; force also replays
	// journals already processed. A kept change reloads the layers: new
	// prelude into the live context, and a fresh claude process with the new
	// lessons.
	dream := func(force bool) (slept bool) {
		if !force && !hasNewWork(*root) {
			return false
		}
		fmt.Println()
		o := dreamOpts
		o.Force = force
		o.Stop = func() bool { return len(lines) > 0 }
		changed, err := sleepPhase(o)
		if err != nil {
			fmt.Fprintln(os.Stderr, "sleep:", err)
			return true
		}
		if !changed {
			return true
		}
		layers = []Layer{loadLayer("harness", harnessDir()), loadLayer("project", projectDir(*root))}
		versions = map[string]string{"harness": layers[0].Version(), "project": layers[1].Version()}
		if err := loadPreludes(eng, layers...); err != nil {
			fmt.Fprintln(os.Stderr, "warning:", err)
		}
		o2 := copts
		if !*bashArm {
			o2.System = sysPrompt(layers...)
		}
		next, err := StartClaudeOpts(o2)
		if err != nil {
			fmt.Fprintln(os.Stderr, "restart claude:", err)
			return true
		}
		cl.Close()
		cl = next
		return true
	}

	prompt := true
	for {
		if prompt {
			// At most one saved question, one line, never waiting on it.
			if q := dueQuestion(*root, *askEvery); q != nil {
				fmt.Println(ui.paint(cCyan, "💭 "+q.Text) + ui.paint(cGray, "   /a <answer> · /skip"))
			}
			fmt.Print(ui.paint(cBold+cMagenta, "› "))
		}
		// The idle clock restarts after every task; at most one sleep per
		// idle stretch.
		var wake <-chan time.Time
		if *idle > 0 && prompt {
			wake = time.After(*idle)
		}
		select {
		case l, ok := <-lines:
			if !ok {
				return
			}
			prompt = true
			switch t := strings.TrimSpace(l); t {
			case "":
			case "/sleep":
				if !dream(false) {
					fmt.Println(ui.paint(cGray, ErrNothingNew.Error()))
				}
			case "/sleep force":
				dream(true)
			case "/skip":
				if _, err := settleQuestion(*root, ""); err != nil {
					fmt.Println(ui.paint(cGray, err.Error()))
				}
			default:
				if a, ok := strings.CutPrefix(t, "/a "); ok {
					if _, err := settleQuestion(*root, strings.TrimSpace(a)); err != nil {
						fmt.Println(ui.paint(cGray, err.Error()))
					} else {
						fmt.Println(ui.paint(cGray, "· noted; the next sleep will use it"))
					}
					continue
				}
				// A slash line is always a command for the REPL, never a task:
				// a typo must not reach the agent.
				if strings.HasPrefix(t, "/") {
					fmt.Println(ui.paint(cGray, "commands: /sleep · /sleep force · /a <answer> · /skip"))
					continue
				}
				task(t)
			}
		case <-wake:
			prompt = dream(false)
		}
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
