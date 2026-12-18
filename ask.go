package main

import (
	"fmt"
	"strconv"
	"strings"
)

// ask(question, options?, {multi, header}?): a question for the human. With
// options it is a choice (one, or several with multi); without, free text.
// In engine mode (-approve) the host GUI shows it; at a terminal the options
// are numbered and the reply may be a number, several numbers, or text.

// AskOption is one choice; JS may pass a plain string for the label.
type AskOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// AskReq is a question as sent to the host.
type AskReq struct {
	Question string      `json:"question"`
	Header   string      `json:"header,omitempty"`
	Options  []AskOption `json:"options,omitempty"`
	Multi    bool        `json:"multi,omitempty"`
}

// AskReply is the human's answer: the option labels picked, free text, or
// nothing (dismissed).
type AskReply struct {
	Choices   []string `json:"choices,omitempty"`
	Text      string   `json:"text,omitempty"`
	Dismissed bool     `json:"dismissed,omitempty"`
}

// Asker shows a question to the human (engine mode: the host GUI) and waits.
// ok is false when nobody answered (the host went away).
type Asker func(q AskReq) (r AskReply, ok bool)

// parseAskOptions accepts strings or {label, description} objects.
func parseAskOptions(raw []any) ([]AskOption, error) {
	var out []AskOption
	seen := map[string]bool{}
	for i, v := range raw {
		var o AskOption
		switch x := v.(type) {
		case string:
			o.Label = x
		case map[string]any:
			o.Label, _ = x["label"].(string)
			o.Description, _ = x["description"].(string)
		default:
			return nil, fmt.Errorf("ask: option %d must be a string or {label, description}", i+1)
		}
		o.Label = strings.TrimSpace(o.Label)
		if o.Label == "" {
			return nil, fmt.Errorf("ask: option %d has no label", i+1)
		}
		if seen[strings.ToLower(o.Label)] {
			return nil, fmt.Errorf("ask: duplicate option %q", o.Label)
		}
		seen[strings.ToLower(o.Label)] = true
		out = append(out, o)
	}
	if len(out) == 1 || len(out) > 9 {
		return nil, fmt.Errorf("ask: give 2-9 options (got %d)", len(out))
	}
	return out, nil
}

// askResult is what ask() returns to JS: a string for a free-text or single
// choice (the picked label, else the typed text, "" if skipped), an array
// of labels for multi (typed text appended as one more entry).
func askResult(q AskReq, r AskReply) any {
	text := strings.TrimSpace(r.Text)
	valid := map[string]bool{}
	for _, o := range q.Options {
		valid[o.Label] = true
	}
	var picked []string
	if !r.Dismissed {
		for _, c := range r.Choices {
			if valid[c] {
				picked = append(picked, c)
			}
		}
	} else {
		text = ""
	}
	if q.Multi {
		out := append([]string{}, picked...)
		if text != "" {
			out = append(out, text)
		}
		return out
	}
	if len(picked) > 0 {
		return picked[0]
	}
	return text
}

// terminalPrompt renders a question for the terminal.
func terminalPrompt(q AskReq) string {
	var b strings.Builder
	b.WriteString(q.Question)
	for i, o := range q.Options {
		fmt.Fprintf(&b, "\n  %d. %s", i+1, o.Label)
		if o.Description != "" {
			b.WriteString(" — " + o.Description)
		}
	}
	if q.Multi {
		b.WriteString("\n  (numbers separated by commas, or type an answer)")
	} else if len(q.Options) > 0 {
		b.WriteString("\n  (a number, or type an answer)")
	}
	return b.String()
}

// parseTerminalReply maps a typed line onto the options: "2" or "1, 3" pick
// by number; anything else is free text.
func parseTerminalReply(q AskReq, line string) AskReply {
	line = strings.TrimSpace(line)
	if len(q.Options) == 0 || line == "" {
		return AskReply{Text: line}
	}
	var picked []string
	for _, f := range strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ' ' }) {
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 || n > len(q.Options) {
			return AskReply{Text: line}
		}
		picked = append(picked, q.Options[n-1].Label)
	}
	if !q.Multi && len(picked) > 1 {
		return AskReply{Text: line}
	}
	return AskReply{Choices: picked}
}
