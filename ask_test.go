package main

import (
	"reflect"
	"testing"
)

func TestParseAskOptions(t *testing.T) {
	cases := []struct {
		name string
		raw  []any
		n    int
		ok   bool
	}{
		{"none", nil, 0, true},
		{"strings", []any{"a", "b"}, 2, true},
		{"objects", []any{map[string]any{"label": "a", "description": "x"}, "b"}, 2, true},
		{"one", []any{"a"}, 0, false},
		{"dup", []any{"a", "A"}, 0, false},
		{"blank", []any{"a", " "}, 0, false},
		{"bad type", []any{"a", 3.0}, 0, false},
	}
	for _, c := range cases {
		got, err := parseAskOptions(c.raw)
		if (err == nil) != c.ok || (c.ok && len(got) != c.n) {
			t.Errorf("%s: got %v, %v", c.name, got, err)
		}
	}
}

func TestAskResult(t *testing.T) {
	one := AskReq{Question: "q", Options: []AskOption{{Label: "a"}, {Label: "b"}}}
	many := one
	many.Multi = true
	cases := []struct {
		name string
		q    AskReq
		r    AskReply
		want any
	}{
		{"single", one, AskReply{Choices: []string{"b"}}, "b"},
		{"single text", one, AskReply{Text: " zed "}, "zed"},
		{"single unknown", one, AskReply{Choices: []string{"x"}}, ""},
		{"dismissed", one, AskReply{Dismissed: true, Text: "t"}, ""},
		{"multi", many, AskReply{Choices: []string{"a", "b"}, Text: "c"}, []string{"a", "b", "c"}},
		{"multi none", many, AskReply{Dismissed: true}, []string{}},
		{"free text", AskReq{Question: "q"}, AskReply{Text: "hi"}, "hi"},
	}
	for _, c := range cases {
		if got := askResult(c.q, c.r); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v, want %#v", c.name, got, c.want)
		}
	}
}

func TestParseTerminalReply(t *testing.T) {
	one := AskReq{Options: []AskOption{{Label: "a"}, {Label: "b"}, {Label: "c"}}}
	many := one
	many.Multi = true
	cases := []struct {
		name string
		q    AskReq
		line string
		want AskReply
	}{
		{"number", one, "2", AskReply{Choices: []string{"b"}}},
		{"text", one, "something", AskReply{Text: "something"}},
		{"two for single", one, "1,2", AskReply{Text: "1,2"}},
		{"multi", many, "1, 3", AskReply{Choices: []string{"a", "c"}}},
		{"out of range", one, "7", AskReply{Text: "7"}},
	}
	for _, c := range cases {
		if got := parseTerminalReply(c.q, c.line); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %#v, want %#v", c.name, got, c.want)
		}
	}
}
