package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func jobsEngine(t *testing.T) (*Engine, chan JobEvent) {
	t.Helper()
	dir := t.TempDir()
	evs := make(chan JobEvent, 8)
	e, err := NewEngine(Config{
		Timeout: 5 * time.Second, MaxWait: 10 * time.Second,
		Root: dir, Store: filepath.Join(dir, "store.json"), Chat: true,
		OnJob: func(ev JobEvent) { evs <- ev },
	}, func() (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e, evs
}

func runJS(t *testing.T, e *Engine, src string) map[string]any {
	t.Helper()
	out, err := e.Run(src)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	var m map[string]any
	if json.Unmarshal([]byte(out), &m) != nil {
		t.Fatalf("not an object: %s", out)
	}
	return m
}

func noEvent(t *testing.T, evs chan JobEvent) {
	t.Helper()
	select {
	case ev := <-evs:
		t.Fatalf("unexpected event %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestJobWaitSeen(t *testing.T) {
	e, evs := jobsEngine(t)
	m := runJS(t, e, "var j = exec('echo out; echo err >&2; exit 3', {background: true}); jobs.wait(j.id)")
	if m["state"] != "exited" || m["code"] != 3.0 || !strings.Contains(m["output"].(string), "out\n") || !strings.Contains(m["output"].(string), "err\n") {
		t.Fatalf("wait: %v", m)
	}
	noEvent(t, evs) // the script saw it end
	if m := runJS(t, e, "jobs.output(j.id)"); m["output"] != "" {
		t.Fatalf("output after wait should be empty: %v", m)
	}
	if m := runJS(t, e, "jobs.output(j.id, {all: true})"); !strings.Contains(m["output"].(string), "out") {
		t.Fatalf("all: %v", m)
	}
}

func TestJobWakeIdle(t *testing.T) {
	e, evs := jobsEngine(t)
	runJS(t, e, "exec('sleep 0.2; echo done-here; exit 2', {background: true})")
	select {
	case ev := <-evs:
		if ev.ID != 1 || ev.Code != 2 || ev.State != "exited" || !strings.Contains(ev.Tail, "done-here") {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no wake-up event")
	}
	noEvent(t, evs) // only once
}

func TestJobEndsDuringScript(t *testing.T) {
	e, evs := jobsEngine(t)
	runJS(t, e, "exec('sleep 0.1', {background: true}); sleep(500); ({})")
	select { // held during the script, sent after it
	case ev := <-evs:
		if ev.ID != 1 {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no event after the script")
	}
	// ended during a script that looked: no event
	runJS(t, e, "exec('sleep 0.1', {background: true}); sleep(500); ({l: jobs.list()})")
	noEvent(t, evs)
}

func TestJobKill(t *testing.T) {
	e, evs := jobsEngine(t)
	m := runJS(t, e, "var k = exec('sleep 30 & wait', {background: true}); ({ok: jobs.kill(k.id), j: jobs.list()[0]})")
	j := m["j"].(map[string]any)
	if m["ok"] != true || j["state"] != "killed" {
		t.Fatalf("kill: %v", m)
	}
	noEvent(t, evs)
	if m := runJS(t, e, "({ok: jobs.kill(k.id)})"); m["ok"] != false {
		t.Fatalf("second kill: %v", m)
	}
}

func TestJobWaitTimeout(t *testing.T) {
	e, _ := jobsEngine(t)
	m := runJS(t, e, "var w = exec('echo a; sleep 5', {background: true}); jobs.wait(w.id, 300)")
	if m["state"] != "running" || m["output"] != "a\n" {
		t.Fatalf("wait timeout: %v", m)
	}
	e.jobs.killAll()
}
