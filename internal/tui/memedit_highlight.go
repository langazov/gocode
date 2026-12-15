package tui

import (
	"regexp"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Source highlighting for the memory editor.
//
// The textarea renders plain text and has no hook for styling it, so the
// rows it produced are restyled afterwards: each is split into its line
// number gutter and its text, and the text is colored as markdown source.
// Two things are left exactly as the textarea drew them — the line under the
// cursor (it carries the cursor cell and the cursor-line fill) and everything
// while a selection is active (its fill would be lost) — which costs nothing:
// the line being typed on is the one line that does not need telling what it
// is.

var (
	editorGutter  = regexp.MustCompile(`^(\s*)(\d+)( )`)
	editorInline  = regexp.MustCompile("(`[^`]+`)|(\\*\\*[^*]+\\*\\*)|(~~[^~]+~~)|(\\[[^\\]]*\\]\\([^)]*\\))")
	editorFence   = regexp.MustCompile("^\\s*(```|~~~)")
	editorHeading = regexp.MustCompile(`^\s*#{1,6}\s`)
	editorRule    = regexp.MustCompile(`^\s*(-{3,}|\*{3,}|_{3,})\s*$`)
)

// highlightEditorRows restyles the textarea's rendered rows as markdown
// source. value is the whole buffer and cursorLine the logical line the
// cursor is on (0-based).
func (a *App) highlightEditorRows(rows []string, value string, cursorLine int) []string {
	gutter := -1
	for _, row := range rows {
		if m := editorGutter.FindStringSubmatch(ansi.Strip(row)); m != nil {
			gutter = len(m[0])
			break
		}
	}
	if gutter < 0 {
		return rows
	}
	source := strings.Split(value, "\n")
	st := a.styles()
	primary := lipgloss.NewStyle().Foreground(a.theme.Primary)
	accent := lipgloss.NewStyle().Foreground(a.theme.Accent)
	code := lipgloss.NewStyle().Foreground(a.theme.Success)

	// inline colors the spans inside a line of prose.
	inline := func(text string, base lipgloss.Style) string {
		var out strings.Builder
		for {
			loc := editorInline.FindStringSubmatchIndex(text)
			if loc == nil {
				out.WriteString(base.Render(text))
				return out.String()
			}
			if loc[0] > 0 {
				out.WriteString(base.Render(text[:loc[0]]))
			}
			span := text[loc[0]:loc[1]]
			switch {
			case loc[2] >= 0:
				out.WriteString(code.Render(span))
			case loc[4] >= 0:
				out.WriteString(base.Bold(true).Render(span))
			case loc[6] >= 0:
				out.WriteString(st.Muted.Strikethrough(true).Render(span))
			default:
				out.WriteString(accent.Underline(true).Render(span))
			}
			text = text[loc[1]:]
		}
	}

	out := make([]string, len(rows))
	line := -1       // logical line of the row being drawn
	inFence := false // inside a fenced code block
	fenceRow := false
	for i, row := range rows {
		plain := ansi.Strip(row)
		if len(plain) < gutter {
			out[i] = row
			continue
		}
		if m := editorGutter.FindStringSubmatch(plain); m != nil {
			n, _ := strconv.Atoi(m[2])
			line = n - 1
			// The fence state at this line is a property of the lines above
			// it, on screen or not. A memory is short; recounting is cheap.
			inFence = false
			for _, above := range source[:min(line, len(source))] {
				if editorFence.MatchString(above) {
					inFence = !inFence
				}
			}
			fenceRow = line < len(source) && editorFence.MatchString(source[line])
		} else if strings.TrimSpace(plain[:gutter]) != "" {
			// Not a gutter at all (the end-of-buffer filler): leave it.
			out[i] = row
			continue
		}
		if line == cursorLine || line < 0 || line >= len(source) {
			out[i] = row
			continue
		}
		text := plain[gutter:]
		full := source[line]
		var styled string
		switch {
		case fenceRow || inFence:
			styled = code.Render(text)
		case editorHeading.MatchString(full):
			styled = primary.Bold(true).Render(text)
		case editorRule.MatchString(full):
			styled = st.Muted.Render(text)
		case strings.HasPrefix(strings.TrimLeft(full, " "), ">"):
			styled = inline(text, st.Muted.Italic(true))
		default:
			// A list marker is colored on the row it is on (the first row
			// of the line); wrapped rows are plain prose.
			if m := listMarker.FindString(text); m != "" && m == listMarker.FindString(full) {
				styled = primary.Render(m) + inline(text[len(m):], st.Text)
			} else {
				styled = inline(text, st.Text)
			}
		}
		out[i] = st.Muted.Render(plain[:gutter]) + styled
	}
	return out
}
