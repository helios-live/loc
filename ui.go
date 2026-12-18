package main

import (
	"fmt"
	"os"
	"strings"
)

// Terminal rendering: each step opens with a bold cyan rule, and every
// section (js, log, result, error) has its own colored gutter.

const (
	cReset   = "\x1b[0m"
	cBold    = "\x1b[1m"
	cDim     = "\x1b[2m"
	cRed     = "\x1b[31m"
	cGreen   = "\x1b[32m"
	cYellow  = "\x1b[33m"
	cMagenta = "\x1b[35m"
	cCyan    = "\x1b[36m"
	cGray    = "\x1b[90m"
)

type UI struct {
	color bool
	width int
}

func newUI() *UI {
	color := os.Getenv("NO_COLOR") == ""
	if fi, err := os.Stdout.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		color = false
	}
	return &UI{color: color, width: 72}
}

func (u *UI) paint(c, s string) string {
	if !u.color {
		return s
	}
	return c + s + cReset
}

func (u *UI) rule(c, label string) {
	head := "━━ " + label + " "
	n := u.width - len([]rune(head))
	if n < 3 {
		n = 3
	}
	fmt.Println(u.paint(c, head+strings.Repeat("━", n)))
}

func (u *UI) task(t string) {
	fmt.Println()
	u.rule(cBold+cMagenta, "TASK  "+t)
}

func (u *UI) step(n, max int) {
	fmt.Println()
	u.rule(cBold+cCyan, fmt.Sprintf("step %d/%d", n, max))
}

// block prints a labelled section with a colored gutter on every line.
func (u *UI) block(c, label, body string) {
	fmt.Println(u.paint(c+cBold, "┃ "+label))
	text := cReset
	if c == cGray {
		text = cDim
	}
	for _, l := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
		fmt.Println(u.paint(c, "┃ ") + u.paint(text, l))
	}
}

func (u *UI) answer(s string) {
	fmt.Println()
	u.rule(cBold+cGreen, "✔ done")
	fmt.Println(s)
}
