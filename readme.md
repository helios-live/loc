# life of code

Headless Claude Code (on the Claude subscription, no API key) driving a
long-lived V8 context from Go. Every Claude reply is plain JavaScript; Go runs
it in the same isolate and sends LOG / RESULT / ERROR back as the next turn.
Claude ends a task by calling `done(answer)`.

## Run

Build with `make` (sets `CGO_CXXFLAGS=-nostdinc++`, which v8go requires,
and uses the Go module proxy). Plain `go build` fails with `FP_NAN` errors.

```bash
make
./loc "compute the first 20 primes and their sum"
```

REPL (the V8 context survives across tasks, until the process exits):

```bash
make run
```

Run JS directly, without Claude (for testing host functions):

```bash
./loc -eval 'fs.list()'
```

Flags: `-model`, `-steps` (max scripts per task, 20), `-timeout` (JS time per
script, 60s; host calls don't count), `-wait` (max timer wait per script, 1m),
`-root` (fs folder, `workspace`), `-store` (store file, `store.json`), `-q`
(hide scripts), `-eval`.

Output: each step opens with a cyan `━━ step N/M` rule; gutters are yellow
(js), gray (log), green (result), red (error); the answer under a green
`━━ ✔ done` rule. Color is off when piped or with `NO_COLOR` set (`ui.go`).

After each task a gray line shows turns, errors, estimated cost (Claude
Code's API-price estimate; nothing is billed per token on the subscription),
tokens and time. The task is journaled in `<root>/.dream/journal/`.

## Sleep (dream state)

```bash
./loc -sleep
```

Replays recent journal tasks and `tests/*.json` with candidate lessons and
preludes, keeps a change only if it wins. The dreamer only reads journals no
full sleep has processed yet; with none new, sleep does nothing. `-force`
dreams over the processed ones too. Flags: `-tries` (candidates, 3),
`-tests` (journal tasks replayed, 5), `-reps` (runs per test, 2), `-par`
(tests at once, 3). Each test run is a full task on the subscription, so a
sleep costs roughly tries × tests × reps tasks.

While tests run, each run prints a line when it starts (`▸ test #rep`) and
ends (`✔`/`✘`, turns, cost, time, `[done/total]`); a gray `…` heartbeat
every minute lists what is still running.

In the REPL, type `/sleep` to dream now over new work, or `/sleep force` to
include journals already processed. The REPL also sleeps on its own after `-idle` (10m) with no input, but only
if a task was journaled since the last full sleep. Typing a task wakes it:
the test runs already going finish first, then the experiment is dropped.
A kept change reloads the prelude into the live context and restarts claude
with the new lessons (claude's conversation history is lost; JS state stays).

Sleep never waits on you. When the agent wants your input but can go on
without it (`later()` in tasks, `ask()` inside a dream, or the dreamer
itself), it saves the question. The REPL shows at most one, as a single line
above the prompt, no more often than `-askevery` (4h). Answer with
`/a <answer>`, dismiss with `/skip`, or ignore it: after 3 showings it is
dropped. At most 3 questions wait at once.

Undo the last kept change of a layer:

```bash
./loc -undo project
```

Layers: `dream/` here (harness, every project) and `<root>/.dream/`
(project). Example harness test: `dream/tests/csv-sum.json`.

## JS API (globals)

| | |
|---|---|
| `console.log`, `done(answer)` | output; finish the task |
| `fs.read/write/list` | confined to `-root`; `..` and symlinks can't escape |
| `fetch(url, {method, headers, body})` | synchronous → `{status, headers, body}`; 30s, 10 MB cap |
| `store.get/set/delete/keys` | JSON on disk, survives restarts |
| `sleep(ms)`, `setTimeout`, `clearTimeout` | the script's event loop waits for timers |
| `ask(question)` | asks at the terminal, returns the answer |
| `later(question, why?)` | saves a question for you to answer later |
| `term.write(text)` | streams to your terminal now; `console.log` is buffered and goes to Claude |
| `term.scroll()` | clear that keeps history: pushes the screen into scrollback |
| `term.size()` | `{cols, rows}` |

No shell access on purpose. Host functions throw real `Error`s. The system
prompt documenting this lives in `claude.go`; host functions in `host.go`;
V8, watchdog and event loop in `engine.go`.

## How it works

- Spawns one `claude -p --input-format stream-json --output-format stream-json`
  process for the whole run, with `--tools ""` (no built-in tools),
  `--setting-sources ""` (no user hooks/settings), `--strict-mcp-config` (no MCP).
- V8 via `github.com/tommie/v8go` (maintained fork of rogchap/v8go; cgo).

## Gotchas

- `GOPROXY` on this machine is `direct`, which git-clones v8go (huge) and
  hangs. The Makefile overrides it with the module proxy.
- `--bare` can't be used: it forces API-key auth.
- Global `~/.claude/CLAUDE.md` is still auto-loaded by Claude Code.

## As a metatron agent (serve mode)

loc speaks the same stream-json protocol as the claude CLI, so metatron runs it
with no code change: point the instance's `claude.binary` at loc.

```yaml
claude:
  binary: /path/to/loc
  backend: cli
  auth: subscription
```

When started with `--input-format stream-json` (as metatron does), loc serves:
each chat message is a task, each script shows as a `js` progress step, and
`done()` is the reply. The inner claude keeps its session on disk; metatron's
`--resume` continues it. `--append-system-prompt` is passed on as context.

- Workspace: `$LOC_ROOT` (default `workspace/` in metatron's work dir), store
  `$LOC_STORE` (default `store.json`).
- Gitea token: `$LOC_GITEA_TOKEN`, else the file `$LOC_GITEA_TOKEN_FILE`,
  else `gitea.token` next to the loc binary. It powers `gitea()` and HTTPS
  clone/push (sent as a header, never written to `.git/config`).
  `LOC_GITEA_URL` for another host.
- Commit identity: `LOC_GIT_NAME` / `LOC_GIT_EMAIL`, else git's own config.
- `--loc-steps N` (via metatron `extra_args`): max scripts per message, 30.
- Needs a working `claude` login on the machine (or metatron's oauth token).

Test locally, no metatron: `./loc -git` gives the REPL the same git globals.

## Deployed: metatron instance `ovpaayqjha` on the agents host

- Built with `make linux` (static binary in `out/loc`; needs Docker, e.g.
  `colima start`). Don't build on the agents host: its disk is nearly full.
- Installed at `/var/lib/metatron/instances/ovpaayqjha/bin/loc` (+ `dream/`),
  uid 1000; the instance's `metatron.yaml` has `claude.binary: /data/bin/loc`
  (backup `metatron.yaml.before-loc`). Reload: HUP the metatron pid in the
  container.
- Gitea: bot user `hefaistos` (team `agents` in org helios: write on all
  repos). Its token is in `/var/lib/metatron/instances/ovpaayqjha/bin/gitea.token`
  (uid 1000, mode 600); commit identity in the instance's `home/.gitconfig`.
- The agent is named Hefaistos (portal Type: Coder).
- Model: whatever tier the app picks; the inner claude goes through the host
  key proxy like any instance.
- Pair link for the app: `/root/loc-pair-url.txt` on the host.
- Listed in the portal as assistant 16 "Loc" of Semper Brand (org 10),
  added straight into `portal.sqlite` (backup `portal.sqlite.before-loc`).

## Bench (Claude Code vs loc vs bash)

```bash
python3 bench/gen.py
./loc -bench bench -steps 30 -reps 3 -par 6
```

Runs every `bench/tasks/*.json` in a fresh temp sandbox per run, in three
arms on the same model: `cc` (plain `claude -p`, default tools, no user
settings/MCP, permissions bypassed), `loc` (this harness) and `bash` (`./loc
-bash`: same loop, replies are bash scripts run in the workspace). Each run
is graded by the task's JS check. Results: `bench/results/<stamp>.json` and
`.html`. `-arms cc,loc` picks arms. Tasks are generated by `bench/gen.py`
(fixed seed, answers baked into the checks): edit it, never the JSON.
`./loc -bash "task"` also works on its own, in `-root`.
Arms `loc-tool` / `bash-tool` are the same with `-tool`: the model acts
through one real tool call (`js` or `bash`) instead of replying with code;
`./loc -tool "task"` runs that way directly. In tool mode a script can
call `finish(answer)` to end the task in that same call (no extra model
turn; cost is then estimated from tokens). Each loc/bash run's steps are
kept in `bench/results/<stamp>/`.

Arm `cc-code` is Claude Code's experimental code mode (it writes JS that
calls its tools). Code mode only starts in an interactive session, so the
bench runs each one in tmux and reads the session transcript:

```bash
./loc -bench bench -arms cc-code \
    -trusted /path/to/folder/claude/already/trusts \
    -reps 3
```

Gotchas: needs `tmux` and Claude Code 2.1.323+; `-trusted` must be a
folder you already accepted the trust dialog for (sandboxes go inside it);
cost is estimated from tokens at Opus prices and time excludes startup.
Every arm runs with the parent's `CLAUDE*`/`ANTHROPIC_*`/`MCP_*` env
removed (code mode refuses to start when run from inside Claude Code).

### Parallel-work bench

```bash
python3 bench/gen_par.py
./loc -bench bench/par -arms cc,loc-tool -steps 40 -reps 3 -par 8
```

Tasks where working in parallel pays: many slow calls to a local service
the bench starts (`{{BASE}}` in a task; every request sleeps 2s), and big
jobs made of independent parts. The report shows the most tool calls made
at once and how many subagents Claude Code started; Claude Code's full
stream is kept in `bench/par/results/<stamp>/*-cc-*.jsonl`.
