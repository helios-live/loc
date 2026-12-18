package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Questions for later: when the agent (during a task or a dream) wants the
// human's input but can go on without it, it saves a question instead of
// asking. The REPL shows at most one, as a single line that doesn't wait,
// and no more often than every -askevery. Unanswered questions are shown
// up to 3 times, then dropped. Answers feed the next dream.

const (
	maxOpenQuestions = 3
	maxShows         = 3
)

type Question struct {
	ID        int    `json:"id"`
	Time      string `json:"time"`
	Source    string `json:"source"` // "task", "dream" or "replay"
	Text      string `json:"text"`
	Why       string `json:"why,omitempty"`
	Status    string `json:"status"` // open, answered, dropped
	Shown     int    `json:"shown"`
	Answer    string `json:"answer,omitempty"`
	Answered  string `json:"answered,omitempty"`
	LastShown string `json:"last_shown,omitempty"`
}

type QuestionBook struct {
	LastShown string     `json:"last_shown,omitempty"` // last time any question was shown
	Current   int        `json:"current,omitempty"`    // the one /a answers
	Items     []Question `json:"items"`
}

var qmu sync.Mutex // dream test runs save questions concurrently

func questionsPath(root string) string { return filepath.Join(projectDir(root), "questions.json") }

func loadQuestions(root string) QuestionBook {
	var b QuestionBook
	if raw, err := os.ReadFile(questionsPath(root)); err == nil {
		json.Unmarshal(raw, &b)
	}
	return b
}

func saveQuestions(root string, b QuestionBook) error {
	if err := os.MkdirAll(projectDir(root), 0o755); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(b, "", "  ")
	tmp := questionsPath(root) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, questionsPath(root))
}

func (b QuestionBook) open() []Question {
	var out []Question
	for _, q := range b.Items {
		if q.Status == "open" {
			out = append(out, q)
		}
	}
	return out
}

// queueQuestion saves a question unless it repeats an open or answered one,
// or too many are already waiting. It says what happened, for the agent.
func queueQuestion(root, source, text, why string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return "empty question, not saved"
	}
	qmu.Lock()
	defer qmu.Unlock()
	b := loadQuestions(root)
	norm := strings.ToLower(text)
	for _, q := range b.Items {
		if q.Status == "dropped" {
			continue
		}
		o := strings.ToLower(q.Text)
		if o == norm || strings.Contains(o, norm) || strings.Contains(norm, o) {
			if q.Status == "answered" {
				return "already answered: " + q.Answer
			}
			return "already saved, not asked twice"
		}
	}
	if len(b.open()) >= maxOpenQuestions {
		return fmt.Sprintf("not saved: %d questions already wait for the human", maxOpenQuestions)
	}
	id := 1
	for _, q := range b.Items {
		if q.ID >= id {
			id = q.ID + 1
		}
	}
	b.Items = append(b.Items, Question{
		ID: id, Time: time.Now().Format(time.RFC3339), Source: source,
		Text: text, Why: strings.TrimSpace(why), Status: "open",
	})
	if err := saveQuestions(root, b); err != nil {
		return "not saved: " + err.Error()
	}
	return "saved; the human will see it later"
}

// dueQuestion returns the open question to show now, if the quiet period
// has passed, and records that it was shown.
func dueQuestion(root string, every time.Duration) *Question {
	qmu.Lock()
	defer qmu.Unlock()
	b := loadQuestions(root)
	if t, err := time.Parse(time.RFC3339, b.LastShown); err == nil && time.Since(t) < every {
		return nil
	}
	for i := range b.Items {
		q := &b.Items[i]
		if q.Status != "open" {
			continue
		}
		if q.Shown >= maxShows {
			q.Status = "dropped"
			continue
		}
		now := time.Now().Format(time.RFC3339)
		q.Shown++
		q.LastShown, b.LastShown, b.Current = now, now, q.ID
		saveQuestions(root, b)
		shown := *q
		return &shown
	}
	saveQuestions(root, b)
	return nil
}

// settleQuestion answers (or, with an empty answer, drops) the question
// last shown.
func settleQuestion(root, answer string) (string, error) {
	qmu.Lock()
	defer qmu.Unlock()
	b := loadQuestions(root)
	for i := range b.Items {
		q := &b.Items[i]
		if q.ID != b.Current || q.Status != "open" {
			continue
		}
		if answer == "" {
			q.Status = "dropped"
		} else {
			q.Status, q.Answer, q.Answered = "answered", answer, time.Now().Format(time.RFC3339)
		}
		b.Current = 0
		return q.Text, saveQuestions(root, b)
	}
	return "", fmt.Errorf("no question is waiting")
}

// questionsForDream lists open questions and recent answers for the dreamer.
func questionsForDream(root string) string {
	b := loadQuestions(root)
	var w, a []string
	for _, q := range b.Items {
		switch q.Status {
		case "open":
			w = append(w, "- "+q.Text)
		case "answered":
			a = append(a, fmt.Sprintf("- Q: %s\n  A: %s", q.Text, q.Answer))
		}
	}
	if len(a) > 10 {
		a = a[len(a)-10:]
	}
	return "waiting for the human (don't ask again):\n" + orNone(strings.Join(w, "\n")) +
		"\n\nanswered by the human (use these; fold lasting ones into lessons):\n" + orNone(strings.Join(a, "\n"))
}
