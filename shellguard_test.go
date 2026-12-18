package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCheckShell(t *testing.T) {
	refused := []string{
		"cd x && gofmt -w jobs.go",
		"sed -n 80,120p agent/claude.go",
		"cat foo.go",
		"head -50 a.txt; tail -n 5 b.txt",
		"grep -rn foo .",
		"rg TODO",
		"sed -i '' 's/a/b/' f.go",
		"echo hi > out.txt",
		"echo hi >> out.txt",
		"go test ./... | tee log.txt",
		"cat <<EOF > f.txt\nhello\nEOF",
		"FOO=1 sudo sed -n 1p x",
		"find . -name '*.go' -exec sed -i 's/a/b/' {} +",
		"bash -c 'cat x'",
		"ls | xargs grep foo",
		"x=$(cat file)",
		"perl -pi -e 's/a/b/' f",
		"go build ./... && cat out",
		"/usr/bin/sed -n 1p f",
		"echo x &> log",
	}
	for _, c := range refused {
		if checkShell(c) == "" {
			t.Errorf("allowed, want refused: %q", c)
		}
	}
	allowed := []string{
		"go build ./... 2>&1",
		"go test ./... 2>&1 | tail -30",
		"go vet ./... | grep -v '^#' | head",
		"make loc >/dev/null 2>&1",
		"git status",
		"ls -la",
		"gofmt -l .",
		"echo 'a > b' && echo \"cat x\"",
		"npm test 2>&1 | sed -n 1,20p",
		"python3 - <<EOF\nprint('cat > x')\nEOF\necho done",
		"go test -run TestX . # cat foo",
		"echo ${HOME} >&2",
		"wc -l *.go",
		"find . -name '*.go'",
		"ps aux | grep -i loc",
	}
	for _, c := range allowed {
		if why := checkShell(c); why != "" {
			t.Errorf("refused, want allowed: %q\n%s", c, why)
		}
	}
	if why := checkShell("sed -n 80,120p f.go"); !strings.Contains(why, "fs.read(path, {from, to") || !strings.Contains(why, "exec.request") {
		t.Errorf("hint missing: %s", why)
	}
}

func TestFsTools(t *testing.T) {
	text := "a\nb\nc\nd\n"
	if got := sliceLines(text, readOpts{From: 2, To: 3}); got != "b\nc\n" {
		t.Errorf("slice: %q", got)
	}
	if got := sliceLines(text, readOpts{From: 3, Numbers: true}); got != "3\tc\n4\td\n" {
		t.Errorf("numbers: %q", got)
	}
	if got := sliceLines(text, readOpts{From: 9}); got != "" {
		t.Errorf("past end: %q", got)
	}
	if _, _, err := editText("x x", "x", "y", false); err == nil {
		t.Error("ambiguous edit allowed")
	}
	if s, n, err := editText("x x", "x", "y", true); err != nil || n != 2 || s != "y y" {
		t.Errorf("all: %q %d %v", s, n, err)
	}
	if _, _, err := editText("abc", "zz", "y", false); err == nil {
		t.Error("missing old allowed")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "a.go")
	if fe, err := writeText(p, "package a\nfunc  F( ) {x:=1;_=x}\n"); err != nil || fe != "" {
		t.Fatal(fe, err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "func F() {") {
		t.Errorf("not gofmt'ed: %s", b)
	}
	if fe, _ := writeText(p, "package a\nfunc {"); fe == "" {
		t.Error("broken go: no gofmt error")
	}
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("hello\nHELLO world\n"), 0o644)
	os.Mkdir(filepath.Join(dir, "node_modules"), 0o755)
	os.WriteFile(filepath.Join(dir, "node_modules", "c.txt"), []byte("hello\n"), 0o644)
	hits, err := grepFiles(dir, "hello", grepOpts{IgnoreCase: true, Glob: "*.txt"}, filepath.Base)
	if err != nil || len(hits) != 2 || hits[1].Line != 2 {
		t.Errorf("grep: %+v %v", hits, err)
	}
}

func TestShellGuardEngine(t *testing.T) {
	dir := t.TempDir()
	answer := ""
	e, err := NewEngine(Config{
		Timeout: 5 * time.Second, MaxWait: 10 * time.Second,
		Root: dir, Store: filepath.Join(dir, "store.json"), Chat: true,
		Approve: func(path, why string) string { return answer },
	}, func() (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	run := func(src string) string {
		out, err := e.Run(src)
		if err != nil {
			return "ERR " + err.Error()
		}
		return out
	}
	steps := []struct{ src, want string }{
		{`fs.write("m.go", "package m\nfunc  F( ) {}\n"); fs.read("m.go", {from: 3, numbers: true})`, "3\tfunc F() {}"},
		{`JSON.stringify(fs.edit("m.go", "F()", "G()"))`, "replaced"},
		{`JSON.stringify(fs.grep("func G"))`, "m.go"},
		{`fs.write("bad.go", "package m\nfunc {")`, "gofmt"},
		{`try { exec("sed -n 1,2p m.go"); "ran" } catch (e) { e.message }`, "refused"},
		{`exec("echo ok | grep ok").stdout`, "ok"},
		{`exec.request("need awk")`, "false"},
	}
	for _, s := range steps {
		if got := run(s.src); !strings.Contains(got, s.want) {
			t.Errorf("%s\n got %s\nwant %s", s.src, got, s.want)
		}
	}
	answer = "once"
	if got := run(`exec.request("need awk") && exec("sed -n 3p m.go").stdout`); !strings.Contains(got, "func G()") {
		t.Errorf("after grant: %s", got)
	}
}
