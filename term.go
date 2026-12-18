package main

import (
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	v8 "github.com/tommie/v8go"
)

// Terminal globals: live output to the human, separate from console.log
// (which is buffered and returned to Claude as the next turn).
//
//	term.write(text)   streams text to the terminal now, no newline added
//	term.scroll()      pushes the screen into scrollback, leaves it blank
//	                   (clear without erasing history)
//	term.size()        {cols, rows}
func (e *Engine) installTerm() {
	e.Out = os.Stdout
	e.ctx.Global().Set("term", e.object(map[string]*v8.Function{
		"write": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			parts := make([]string, 0, len(info.Args()))
			for _, a := range info.Args() {
				parts = append(parts, e.show(a))
			}
			_, err := io.WriteString(e.Out, strings.Join(parts, ""))
			return nil, err
		}),
		"scroll": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			if !isTTY(e.Out) {
				return nil, nil
			}
			_, rows := termSize()
			// Newlines push every visible line into scrollback; then home.
			_, err := io.WriteString(e.Out, strings.Repeat("\n", rows)+"\x1b[H")
			return nil, err
		}),
		"size": e.host(func(info *v8.FunctionCallbackInfo) (*v8.Value, error) {
			c, r := termSize()
			return e.toJS(map[string]int{"cols": c, "rows": r})
		}),
	}))
}

func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// termSize asks the controlling terminal; falls back to 80x24.
func termSize() (cols, rows int) {
	cols, rows = 80, 24
	cmd := exec.Command("stty", "size")
	if tty, err := os.Open("/dev/tty"); err == nil {
		defer tty.Close()
		cmd.Stdin = tty
		if out, err := cmd.Output(); err == nil {
			f := strings.Fields(string(out))
			if len(f) == 2 {
				if r, err := strconv.Atoi(f[0]); err == nil && r > 0 {
					rows = r
				}
				if c, err := strconv.Atoi(f[1]); err == nil && c > 0 {
					cols = c
				}
			}
		}
	}
	return
}
