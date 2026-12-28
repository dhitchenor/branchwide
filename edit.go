package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

type Edit struct {
	Path     string `json:"path"`
	Scope    string `json:"scope"` // "same", "line" or "all"
	Line     int    `json:"line"`
	LineText string `json:"lineText"`
	Find     string `json:"find"`
	Replace  string `json:"replace"`
	// Remove deletes the whole line instead of replacing text in it.
	Remove bool `json:"remove"`
}

type LineChange struct {
	Line int    `json:"line"`
	Old  string `json:"old"`
	New  string `json:"new"`

	Removed bool `json:"removed,omitempty"`
}

const (
	alreadyDone     = "already has the new text"
	nothingToRemove = "has no such line to remove"
)

// satisfied reports whether a branch needs nothing for this reason
func satisfied(reason string) bool {
	return reason == alreadyDone || reason == nothingToRemove
}

func (e *Edit) validate() error {
	e.Path = strings.TrimPrefix(strings.TrimSpace(e.Path), "./")
	where := fmt.Sprintf("%s line %d: ", e.Path, e.Line)
	switch {
	case e.Path == "":
		return errors.New("choose a file")
	case e.Remove && e.Scope != "all":
		if e.Scope != "same" && e.Scope != "line" {
			return errors.New("choose where to make the change")
		}
		if strings.TrimSpace(e.LineText) == "" {
			return errors.New(where + "choose a line that isn't blank")
		}
		return nil
	case e.Find == "":
		return errors.New(where + "enter the old text")
	case strings.ContainsAny(e.Find+e.Replace, "\r\n"):
		return errors.New(where + "the old and new text must each be a single line")
	case e.Find == e.Replace && !e.Remove:
		return errors.New(where + "the old and new text are the same")
	}
	switch e.Scope {
	case "all":
	case "line":
		if e.Line < 1 {
			return errors.New("choose a line")
		}
	case "same":
		if !strings.Contains(e.LineText, e.Find) {
			return errors.New(where + "the old text isn't on that line")
		}
		if strings.TrimSpace(e.LineText) == "" {
			return errors.New(where + "choose a line that isn't blank")
		}
	default:
		return errors.New("choose where to make the change")
	}
	return nil
}

func splitLines(content string) []string {
	lines := strings.SplitAfter(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func lineBody(line string) string {
	return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
}

func isBinary(content string) bool {
	return strings.Contains(content[:min(len(content), 8000)], "\x00")
}

// covers reports whether the edit is aimed at this line
func (e *Edit) covers(number int, body string) bool {
	switch e.Scope {
	case "line":
		// The same number is often a different line on another branch
		return number == e.Line && (!e.Remove || strings.TrimSpace(body) == strings.TrimSpace(e.LineText))
	case "same":
		// Indentation is ignored: it is the part most likely to differ
		// between branches
		return strings.TrimSpace(body) == strings.TrimSpace(e.LineText)
	}
	return true
}

// wants reports whether the edit has something to do on this line.
func (e *Edit) wants(number int, body string) bool {
	if !e.covers(number, body) {
		return false
	}
	return e.Remove && e.Scope != "all" || strings.Contains(body, e.Find)
}

type span struct {
	start, end int
	text       string
}

// rewrite makes all the edits to one line at once, each looks for its old text
// in the original line, so no edit overwrites another
func rewrite(body string, edits []*Edit) (string, error) {
	var spans []span
	for _, e := range edits {
		for from := 0; ; {
			i := strings.Index(body[from:], e.Find)
			if i < 0 {
				break
			}
			s := span{from + i, from + i + len(e.Find), e.Replace}
			from = s.end
			// Picking two identical lines asks for the same change twice.
			if !slices.Contains(spans, s) {
				spans = append(spans, s)
			}
		}
	}
	slices.SortFunc(spans, func(a, b span) int { return a.start - b.start })
	var out strings.Builder
	at := 0
	for _, s := range spans {
		if s.start < at {
			return "", errors.New("two of the changes overlap")
		}
		out.WriteString(body[at:s.start] + s.text)
		at = s.end
	}
	return out.String() + body[at:], nil
}

// applyEdits returns the edited content and changed lines
func applyEdits(content string, edits []*Edit) (result string, changes []LineChange, reasons []string, err error) {
	reasons = make([]string, len(edits))
	if isBinary(content) {
		for i := range reasons {
			reasons[i] = "the file is binary"
		}
		return content, nil, reasons, nil
	}
	lines := splitLines(content)
	hit := make([]bool, len(edits))
	kept := make([]string, 0, len(lines))
	for n, line := range lines {
		body := lineBody(line)
		var here []*Edit
		for i, e := range edits {
			if e.wants(n+1, body) {
				here = append(here, e)
				hit[i] = true
			}
		}
		if len(here) == 0 {
			kept = append(kept, line)
			continue
		}
		if slices.ContainsFunc(here, func(e *Edit) bool { return e.Remove }) {
			if slices.ContainsFunc(here, func(e *Edit) bool { return !e.Remove }) {
				return "", nil, nil, fmt.Errorf("one change removes line %d and another edits it", n+1)
			}
			changes = append(changes, LineChange{Line: n + 1, Old: body, Removed: true})
			continue
		}
		edited, err := rewrite(body, here)
		if err != nil {
			return "", nil, nil, fmt.Errorf("%w on line %d", err, n+1)
		}
		if edited != body {
			changes = append(changes, LineChange{Line: n + 1, Old: body, New: edited})
		}
		kept = append(kept, edited+line[len(body):])
	}
	for i, e := range edits {
		if !hit[i] {
			reasons[i] = e.missing(content, edits)
		}
	}
	return strings.Join(kept, ""), changes, reasons, nil
}

func (e *Edit) missing(content string, edits []*Edit) string {
	lines := splitLines(content)
	if e.Remove {
		if e.Scope == "line" && e.Line <= len(lines) {
			return "that line is different here"
		}
		return nothingToRemove
	}
	switch e.Scope {
	case "line":
		if e.Line > len(lines) {
			return fmt.Sprintf("the file has only %d lines", len(lines))
		}
		if e.Replace != "" && strings.Contains(lineBody(lines[e.Line-1]), e.Replace) {
			return alreadyDone
		}
		return "that line doesn't contain the old text"
	case "same":
		var together []*Edit
		for _, other := range edits {
			if other.Scope == "same" && !other.Remove && strings.TrimSpace(other.LineText) == strings.TrimSpace(e.LineText) {
				together = append(together, other)
			}
		}
		if done, err := rewrite(e.LineText, together); err == nil {
			for _, line := range lines {
				if strings.TrimSpace(line) == strings.TrimSpace(done) {
					return alreadyDone
				}
			}
		}
		return "doesn't have this line"
	}
	return "doesn't contain the old text"
}
