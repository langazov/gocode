package tui

import (
	"regexp"
	"strconv"
	"strings"
)

// The markdown editor's text operations. They are pure functions over a line
// (or a line and a column) so the editing rules can be tested without a
// terminal; memedit.go applies them to the textarea.

// listMarker matches the leading structure of a list or quote line: indent,
// then a task marker, a bullet, a numbered marker or a quote marker. The task
// form is listed before the bullet it starts with.
var listMarker = regexp.MustCompile(`^(\s*)(?:([-*+]) \[([ xX])\] |([-*+]) |(\d+)([.)]) |(> ?))`)

// headingMarker matches an ATX heading prefix.
var headingMarker = regexp.MustCompile(`^(#{1,6})\s+`)

// continueList decides what enter does at the end of line.
//
// On a list or quote line with content, the new line starts with the next
// marker: the same bullet, the next number, an unticked task, another quote.
// On a line that is only a marker, enter ends the list instead: the marker is
// removed and the cursor stays on the now-empty line, which is how every
// markdown editor lets you leave a list without reaching for backspace.
//
// insert is the text to add after the newline; clear means "empty this line
// instead of adding one". Both zero for an ordinary line.
func continueList(line string) (insert string, clear bool) {
	m := listMarker.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	if strings.TrimSpace(line[len(m[0]):]) == "" {
		return "", true
	}
	indent := m[1]
	switch {
	case m[2] != "":
		return indent + m[2] + " [ ] ", false
	case m[4] != "":
		return indent + m[4] + " ", false
	case m[5] != "":
		n, _ := strconv.Atoi(m[5])
		return indent + strconv.Itoa(n+1) + m[6] + " ", false
	default:
		return indent + "> ", false
	}
}

// lineKind names a block-level format a line can be switched to.
type lineKind int

const (
	lineBullet lineKind = iota
	lineNumbered
	lineTask
	lineQuote
)

// stripBlockPrefix removes whatever block marker a line carries (heading,
// list, task, quote) and returns the indent and the bare text.
func stripBlockPrefix(line string) (indent, text string) {
	if m := listMarker.FindStringSubmatch(line); m != nil {
		return m[1], line[len(m[0]):]
	}
	trimmed := strings.TrimLeft(line, " \t")
	indent = line[:len(line)-len(trimmed)]
	if m := headingMarker.FindString(trimmed); m != "" {
		return indent, trimmed[len(m):]
	}
	return indent, trimmed
}

// toggleLineKind switches a line to a list/quote form, or back to plain text
// when it already has that form. Switching between forms replaces the marker
// rather than stacking a second one in front of it.
func toggleLineKind(line string, kind lineKind) string {
	indent, text := stripBlockPrefix(line)
	m := listMarker.FindStringSubmatch(line)
	has := func(k lineKind) bool {
		if m == nil {
			return false
		}
		switch k {
		case lineTask:
			return m[2] != ""
		case lineBullet:
			return m[4] != ""
		case lineNumbered:
			return m[5] != ""
		default:
			return m[7] != ""
		}
	}
	if has(kind) {
		return indent + text
	}
	switch kind {
	case lineBullet:
		return indent + "- " + text
	case lineNumbered:
		return indent + "1. " + text
	case lineTask:
		return indent + "- [ ] " + text
	default:
		return indent + "> " + text
	}
}

// toggleHeading sets a line to the given heading level, or back to plain
// text when it is already that level.
func toggleHeading(line string, level int) string {
	trimmed := strings.TrimLeft(line, " \t")
	if m := headingMarker.FindStringSubmatch(trimmed); m != nil && len(m[1]) == level {
		return trimmed[len(m[0]):]
	}
	_, text := stripBlockPrefix(line)
	return strings.Repeat("#", level) + " " + text
}

// toggleTaskDone flips a task line between done and not done. A line that is
// not a task is returned unchanged, with ok false.
func toggleTaskDone(line string) (string, bool) {
	m := listMarker.FindStringSubmatch(line)
	if m == nil || m[2] == "" {
		return line, false
	}
	mark := "x"
	if m[3] != " " {
		mark = " "
	}
	return m[1] + m[2] + " [" + mark + "] " + line[len(m[0]):], true
}

// editorIndent is one level of list nesting.
const editorIndent = "  "

// indentLine nests a line one level deeper; outdentLine brings it back, and
// leaves a line with no indent alone.
func indentLine(line string) string { return editorIndent + line }

func outdentLine(line string) string {
	switch {
	case strings.HasPrefix(line, editorIndent):
		return line[len(editorIndent):]
	case strings.HasPrefix(line, " "), strings.HasPrefix(line, "\t"):
		return line[1:]
	}
	return line
}

// wordCount counts whitespace-separated words, for the status line.
func wordCount(text string) int { return len(strings.Fields(text)) }
