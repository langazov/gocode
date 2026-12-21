package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/langazov/gocode-go/internal/global"
	"github.com/langazov/gocode-go/internal/llm"
)

// What one tool result may add to the model's context. Matches MAX_LINES and
// MAX_BYTES in packages/opencode/src/tool/truncation.ts.
//
// maxPersistedToolOutputBytes (runner_tools.go) is a different limit with a
// different job: it keeps a database row from growing without bound, and at
// 512 KiB it is roughly 128k tokens — a single `cat` of a large file, or one
// verbose test run, could fill a 200k window on its own and force a
// compaction that threw away everything before it. This is the limit that
// protects the conversation.
const (
	maxToolOutputLines = 2000
	maxToolOutputBytes = 50 * 1024
)

// selfBoundedTools page their own output and say how to get the next page; a
// second cut here would only point the model at a copy of a file it can
// already read.
var selfBoundedTools = map[string]bool{"read": true}

// boundToolOutput trims an oversized result to its head and writes the whole
// thing to ToolOutputDir, telling the model where it is. Nothing is lost: the
// model can grep the saved file or page through it with read, which is nearly
// always a better use of context than the raw output.
func (r *Runner) boundToolOutput(call llm.ToolCall, output string) string {
	if r.ToolOutputDir == "" || selfBoundedTools[call.Name] {
		return output
	}
	head, cut := headOfOutput(output, maxToolOutputLines, maxToolOutputBytes)
	if !cut {
		return output
	}
	hint := "The output was truncated: it is too large to show in full."
	if path, err := r.saveToolOutput(call.ID, output); err == nil {
		hint = fmt.Sprintf("The output was truncated: it is too large to show in full. "+
			"The complete output (%d bytes) was saved to: %s\n"+
			"Use grep to search it, or read with offset and limit to view a specific part. "+
			"Do not re-run the command just to see more.", len(output), path)
	} else {
		global.LogBackground("session: saving tool output for %s: %v", call.ID, err)
	}
	return head + "\n\n...\n\n" + hint
}

// headOfOutput returns the leading part of text that fits both limits, cut on
// a line boundary where one exists, and whether anything was cut.
func headOfOutput(text string, maxLines, maxBytes int) (string, bool) {
	if len(text) <= maxBytes && strings.Count(text, "\n") < maxLines {
		return text, false
	}
	end := 0
	lines := 0
	for end < len(text) && lines < maxLines {
		next := strings.IndexByte(text[end:], '\n')
		lineEnd := len(text)
		if next >= 0 {
			lineEnd = end + next + 1
		}
		if lineEnd > maxBytes {
			break
		}
		end = lineEnd
		lines++
	}
	if end == 0 {
		// A single line longer than the whole budget: cut inside it, on a
		// rune boundary.
		end = maxBytes
		if end > len(text) {
			end = len(text)
		}
		for end > 0 && end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
	}
	if end >= len(text) {
		return text, false
	}
	return strings.TrimRight(text[:end], "\n"), true
}

func (r *Runner) saveToolOutput(callID, output string) (string, error) {
	if err := os.MkdirAll(r.ToolOutputDir, 0o700); err != nil {
		return "", err
	}
	name := sanitizeFileName(callID)
	if name == "" {
		name = "output"
	}
	path := filepath.Join(r.ToolOutputDir, name+".txt")
	if err := os.WriteFile(path, []byte(output), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// sanitizeFileName keeps a provider-supplied call ID from naming anything but
// a plain file in the output directory.
func sanitizeFileName(name string) string {
	var out strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			out.WriteRune(r)
		default:
			out.WriteByte('_')
		}
		if out.Len() >= 120 {
			break
		}
	}
	return out.String()
}

// toolOutputError is a tool failure that came with output. Its text is what
// the model reads as the tool result: the output first, then what went wrong.
type toolOutputError struct {
	output string
	cause  error
}

func (e *toolOutputError) Error() string { return e.output + "\n\n" + e.cause.Error() }
func (e *toolOutputError) Unwrap() error { return e.cause }
