package builtins

import (
	"strings"
)

// span is a byte range of the file to be replaced.
type span struct{ start, end int }

// How a set of edit targets was found.
const (
	matchExact      = ""
	matchWhitespace = "whitespace"
	matchEscapes    = "escapes"
)

// findEditTargets locates oldString in text. An exact match is always
// preferred; when there is none, two forgiving matchers are tried, in order.
//
// Models reproduce code from memory of a read, and what they get wrong is
// rarely the code: it is the indentation (tabs for spaces, one level off), a
// trailing space, or an escape written out literally. Failing those edits
// costs a re-read and a retry each time, and weaker models loop on them.
// Upstream answers with a chain of nine replacers
// (packages/opencode/src/tool/edit.ts); these two cover the same ground —
// line-trimmed, whitespace-normalized and indentation-flexible in the first,
// escape-normalized in the second — without the fuzzier block-anchor
// matchers, which can pick the wrong block.
//
// Every matcher returns the ranges of the *file's own text* to replace, so
// what is not matched is left byte for byte as it was.
func findEditTargets(text, oldString string) ([]span, string) {
	if spans := exactSpans(text, oldString); len(spans) > 0 {
		return spans, matchExact
	}
	if spans := whitespaceSpans(text, oldString); len(spans) > 0 {
		return spans, matchWhitespace
	}
	if unescaped := unescapeLiteral(oldString); unescaped != oldString {
		if spans := exactSpans(text, unescaped); len(spans) > 0 {
			return spans, matchEscapes
		}
	}
	return nil, matchExact
}

func exactSpans(text, search string) []span {
	if search == "" {
		return nil
	}
	var spans []span
	offset := 0
	for {
		index := strings.Index(text[offset:], search)
		if index == -1 {
			return spans
		}
		start := offset + index
		spans = append(spans, span{start, start + len(search)})
		offset = start + len(search)
	}
}

// normalizeLine reduces a line to its tokens: leading and trailing whitespace
// gone, inner runs collapsed.
func normalizeLine(line string) string {
	return strings.Join(strings.Fields(line), " ")
}

// whitespaceSpans matches oldString against whole lines of text, comparing
// line by line with whitespace differences ignored. Matches do not overlap.
func whitespaceSpans(text, oldString string) []span {
	wanted := strings.Split(strings.ReplaceAll(oldString, "\r\n", "\n"), "\n")
	// A trailing newline in oldString is an empty last element, not a line.
	for len(wanted) > 0 && strings.TrimSpace(wanted[len(wanted)-1]) == "" {
		wanted = wanted[:len(wanted)-1]
	}
	for len(wanted) > 0 && strings.TrimSpace(wanted[0]) == "" {
		wanted = wanted[1:]
	}
	if len(wanted) == 0 {
		return nil
	}
	for i := range wanted {
		wanted[i] = normalizeLine(wanted[i])
	}

	// Line start offsets, and each line's content end (before its terminator).
	type line struct {
		start, end int
		norm       string
	}
	var lines []line
	for offset := 0; offset <= len(text); {
		next := strings.IndexByte(text[offset:], '\n')
		end := len(text)
		advance := len(text) + 1
		if next >= 0 {
			end = offset + next
			advance = end + 1
		}
		content := strings.TrimSuffix(text[offset:end], "\r")
		lines = append(lines, line{offset, offset + len(content), normalizeLine(content)})
		offset = advance
	}

	var spans []span
	for i := 0; i+len(wanted) <= len(lines); {
		matched := true
		for j := range wanted {
			if lines[i+j].norm != wanted[j] {
				matched = false
				break
			}
		}
		if !matched {
			i++
			continue
		}
		spans = append(spans, span{lines[i].start, lines[i+len(wanted)-1].end})
		i += len(wanted)
	}
	return spans
}

// unescapeLiteral turns escape sequences written out as two characters into
// the characters they name.
func unescapeLiteral(value string) string {
	if !strings.Contains(value, `\`) {
		return value
	}
	return strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\r`, "\r", `\"`, `"`, `\'`, `'`, "\\`", "`", `\\`, `\`).Replace(value)
}

// leadingWhitespace returns the indentation of a line.
func leadingWhitespace(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, " \t"))]
}

// firstContentLine returns the first line of text that is not blank.
func firstContentLine(text string) (string, bool) {
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) != "" {
			return line, true
		}
	}
	return "", false
}

// prepareWhitespaceReplacement shapes newString for a whitespace-tolerant
// match of oldString against matched, the file's own text.
//
// The match covered whole lines without their final terminator, so a trailing
// newline that oldString carried is dropped from newString too. And when the
// model's indentation was off by a constant prefix — it wrote the block flush
// left, or with spaces where the file has tabs — newString is shifted the
// same way, so the replacement lands at the depth of the code it replaces
// instead of at the depth of the model's mistake.
func prepareWhitespaceReplacement(matched, oldString, newString string) string {
	oldString = strings.ReplaceAll(oldString, "\r\n", "\n")
	ending := "\n"
	if strings.Contains(newString, "\r\n") {
		ending = "\r\n"
	}
	replacement := strings.ReplaceAll(newString, "\r\n", "\n")
	if strings.HasSuffix(oldString, "\n") {
		replacement = strings.TrimSuffix(replacement, "\n")
	}
	// Leading blank lines in oldString were not part of the match either.
	if strings.HasPrefix(oldString, "\n") {
		replacement = strings.TrimPrefix(replacement, "\n")
	}
	fileLine, okFile := firstContentLine(strings.ReplaceAll(matched, "\r\n", "\n"))
	oldLine, okOld := firstContentLine(oldString)
	if okFile && okOld {
		fileIndent, oldIndent := leadingWhitespace(fileLine), leadingWhitespace(oldLine)
		if fileIndent != oldIndent {
			lines := strings.Split(replacement, "\n")
			for i, line := range lines {
				if strings.TrimSpace(line) == "" {
					continue
				}
				if strings.HasPrefix(line, oldIndent) {
					lines[i] = fileIndent + line[len(oldIndent):]
				}
			}
			replacement = strings.Join(lines, "\n")
		}
	}
	if ending != "\n" {
		replacement = strings.ReplaceAll(replacement, "\n", ending)
	}
	return replacement
}
