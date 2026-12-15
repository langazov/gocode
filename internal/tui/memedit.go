package tui

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/langazov/gocode-go/internal/tui/client"
	"github.com/langazov/gocode-go/internal/tui/theme"
)

// The memory editor: a full-screen markdown editor for one memory, opened
// from the /memory manager's "new" and "edit" actions. See
// TUI_RECOMENDATIONS §6.6.
//
// A memory is markdown that lands in every system prompt, and it is often
// more than a sentence: a checklist, a set of rules, a snippet. It used to be
// edited in the one-line input every other dialog uses, where a second line
// could not be typed at all and an existing multi-line memory was shown
// flattened. This is a route, like the diff viewer, not a dialog: it owns the
// screen and its own key table while open.

// memoryEditor is the editor's state. nil on App while it is closed.
type memoryEditor struct {
	id       string // "" while the memory has not been saved yet
	scope    string
	saved    client.Memory // what the server has; the dirty check compares against it
	area     textarea.Model
	preview  bool
	undo     []editSnapshot
	redo     []editSnapshot
	lastKind editKind
	// discardArmed is set by the first esc on a modified buffer; the second
	// discards. Any other key disarms it.
	discardArmed bool
	// status is a one-line message for the hint row (a failed save, what an
	// action did); cleared by the next key.
	status    string
	statusErr bool
	saving    bool
	// reading is the narrow-terminal form of the preview: it replaces the
	// editor instead of sitting beside it, so it is a mode switched into
	// with ctrl+p, never the state the editor opens in.
	reading bool
	// previewTop is the preview's scroll position while reading.
	previewTop int
	// previewRows caches the rendered preview for previewText at
	// previewWidth under previewEpoch (see memoryPreviewRows).
	previewRows  []string
	previewText  string
	previewWidth int
	previewEpoch uint64
}

// editSnapshot is one undo step: the text and where the cursor was.
type editSnapshot struct {
	value     string
	line, col int
}

type editKind int

const (
	editNone editKind = iota
	editTyping
	editOther
)

// memoryEditorUndoMax bounds the undo history; a memory is small, so this is
// far more steps than a session of edits needs.
const memoryEditorUndoMax = 300

// memoryEditorSplitMin is the width from which the preview sits beside the
// editor. Below it the two alternate, since two 35-column panes read worse
// than one 78-column one.
const memoryEditorSplitMin = 100

// openMemoryEditor opens the editor on a memory. A zero ID means a new one.
func (a *App) openMemoryEditor(memory client.Memory) {
	if memory.Scope == "" {
		memory.Scope = "project"
	}
	area := textarea.New()
	area.Prompt = ""
	area.Placeholder = "Write the memory in markdown…"
	area.CharLimit = 0
	area.ShowLineNumbers = true
	area.SetStyles(memoryEditorStyles(a.theme))
	// Keys the editor takes for itself are unbound in the textarea, so its
	// own table is the only one that answers them.
	area.KeyMap.LinePrevious.SetKeys("up")        // ctrl+p: preview
	area.KeyMap.CharacterBackward.SetKeys("left") // ctrl+b: bold
	area.KeyMap.SelectAll.SetKeys("ctrl+shift+a") // ctrl+g: scope
	area.KeyMap.TransposeCharacterBackward.SetEnabled(false)
	area.SetValue(memory.Content)
	moveCursorToDocumentEnd(&area)
	area.Focus()

	a.closeOverlay()
	a.memEdit = &memoryEditor{
		id:      memory.ID,
		scope:   memory.Scope,
		saved:   memory,
		area:    area,
		preview: true,
	}
}

func memoryEditorStyles(t theme.Theme) textarea.Styles {
	styles := textarea.DefaultStyles(t.Dark)
	muted := lipgloss.NewStyle().Foreground(t.TextMuted)
	text := lipgloss.NewStyle().Foreground(t.Text)
	for _, state := range []*textarea.StyleState{&styles.Focused, &styles.Blurred} {
		state.Text = text
		state.CursorLine = lipgloss.NewStyle().Background(t.BackgroundElement)
		state.LineNumber = muted
		state.CursorLineNumber = lipgloss.NewStyle().Foreground(t.Primary).Background(t.BackgroundElement)
		state.Placeholder = muted
		state.EndOfBuffer = muted
		state.Selection = lipgloss.NewStyle().Foreground(t.SelectedListItemText).Background(t.Primary)
	}
	return styles
}

// dirty reports whether closing now would lose something.
func (e *memoryEditor) dirty() bool {
	return strings.TrimSpace(e.area.Value()) != strings.TrimSpace(e.saved.Content) ||
		(e.id != "" && e.scope != e.saved.Scope)
}

// --- cursor and text plumbing ------------------------------------------------

func (e *memoryEditor) snapshot() editSnapshot {
	return editSnapshot{value: e.area.Value(), line: e.area.Line(), col: e.area.Column()}
}

// setText replaces the buffer and puts the cursor at a logical line/column.
// CursorDown moves by visual row on a wrapped line, hence the loop on Line().
func (e *memoryEditor) setText(value string, line, col int) {
	e.area.SetValue(value)
	e.area.MoveToBegin()
	for e.area.Line() < line && e.area.Line() < e.area.LineCount()-1 {
		e.area.CursorDown()
	}
	e.area.SetCursorColumn(max(col, 0))
}

// pushUndo records the state before a change. Typing coalesces: a run of
// ordinary characters is one step, so undo removes a word's worth of typing
// rather than a letter.
func (e *memoryEditor) pushUndo(before editSnapshot, kind editKind) {
	if kind == editTyping && e.lastKind == editTyping {
		return
	}
	e.undo = append(e.undo, before)
	if len(e.undo) > memoryEditorUndoMax {
		e.undo = e.undo[len(e.undo)-memoryEditorUndoMax:]
	}
	e.redo = nil
	e.lastKind = kind
}

// apply runs a change and records it as one undo step if it changed anything.
func (e *memoryEditor) apply(change func()) {
	before := e.snapshot()
	change()
	if e.area.Value() != before.value {
		e.pushUndo(before, editOther)
	}
}

func (e *memoryEditor) undoStep() bool {
	if len(e.undo) == 0 {
		return false
	}
	e.redo = append(e.redo, e.snapshot())
	last := e.undo[len(e.undo)-1]
	e.undo = e.undo[:len(e.undo)-1]
	e.setText(last.value, last.line, last.col)
	e.lastKind = editNone
	return true
}

func (e *memoryEditor) redoStep() bool {
	if len(e.redo) == 0 {
		return false
	}
	e.undo = append(e.undo, e.snapshot())
	next := e.redo[len(e.redo)-1]
	e.redo = e.redo[:len(e.redo)-1]
	e.setText(next.value, next.line, next.col)
	e.lastKind = editNone
	return true
}

// currentLine is the logical line under the cursor.
func (e *memoryEditor) currentLine() string {
	lines := strings.Split(e.area.Value(), "\n")
	if row := e.area.Line(); row < len(lines) {
		return lines[row]
	}
	return ""
}

// mapLine rewrites the line under the cursor and keeps the cursor on the
// same character, shifted by however much the line's prefix grew or shrank.
func (e *memoryEditor) mapLine(rewrite func(string) string) {
	e.apply(func() {
		lines := strings.Split(e.area.Value(), "\n")
		row, col := e.area.Line(), e.area.Column()
		if row >= len(lines) {
			return
		}
		before := lines[row]
		after := rewrite(before)
		if after == before {
			return
		}
		lines[row] = after
		col += len([]rune(after)) - len([]rune(before))
		e.setText(strings.Join(lines, "\n"), row, min(max(col, 0), len([]rune(after))))
	})
}

// wrapInline surrounds the selection with a marker, or with none selected
// inserts the pair and leaves the cursor between them.
func (e *memoryEditor) wrapInline(marker string) {
	e.apply(func() {
		if e.area.HasSelection() {
			text := e.area.SelectedText()
			e.area.DeleteSelection()
			e.area.InsertString(marker + text + marker)
			return
		}
		e.area.InsertString(marker + marker)
		e.area.SetCursorColumn(e.area.Column() - len([]rune(marker)))
	})
}

// insertLink wraps the selection as a link's text, or inserts an empty link,
// and leaves the cursor where the URL goes.
func (e *memoryEditor) insertLink() {
	e.apply(func() {
		text := ""
		if e.area.HasSelection() {
			text = e.area.SelectedText()
			e.area.DeleteSelection()
		}
		e.area.InsertString("[" + text + "]()")
		e.area.SetCursorColumn(e.area.Column() - 1)
	})
}

// insertBlock puts a block on its own lines at the cursor. cursorUp is how
// many lines to move back afterwards (into a fence, say).
func (e *memoryEditor) insertBlock(block string, cursorUp int) {
	e.apply(func() {
		if e.currentLine() != "" {
			e.area.CursorEnd()
			e.area.InsertString("\n")
		}
		e.area.InsertString(block)
		for i := 0; i < cursorUp; i++ {
			e.area.CursorUp()
		}
	})
}

// --- keys --------------------------------------------------------------------

// handleMemoryEditorKey is the editor's whole key table; none of the chat
// view's chords apply while it is open (the same rule the diff viewer has).
//
//	ctrl+s   save                 esc      close (twice to discard changes)
//	ctrl+o   actions menu         ctrl+p   show / hide the preview
//	ctrl+g   project / global     ctrl+z / ctrl+y   undo / redo
//	ctrl+b   bold                 alt+i    italic      alt+e   code
//	alt+k    link                 alt+1-3  heading     alt+t   task
//	enter    continues a list     tab / shift+tab   indent / outdent
func (a *App) handleMemoryEditorKey(msg tea.KeyMsg) tea.Cmd {
	e := a.memEdit
	key := msg.String()
	if key != "esc" && key != "escape" && key != "ctrl+c" {
		e.discardArmed = false
	}
	if e.saving {
		return nil
	}
	e.status, e.statusErr = "", false

	switch key {
	case "ctrl+s":
		return a.saveMemoryEditor()
	case "esc", "escape", "ctrl+c":
		if e.dirty() && !e.discardArmed {
			e.discardArmed = true
			return nil
		}
		return a.closeMemoryEditor()
	case "ctrl+o":
		a.memoryEditorMenu()
		return nil
	case "ctrl+p":
		a.toggleMemoryEditorPreview()
		return nil
	case "ctrl+g":
		a.toggleMemoryEditorScope()
		return nil
	case "ctrl+z":
		if !e.undoStep() {
			e.status = "nothing to undo"
		}
		return nil
	case "ctrl+y", "ctrl+shift+z":
		if !e.redoStep() {
			e.status = "nothing to redo"
		}
		return nil
	}

	// With only the preview on screen there is no cursor to type at: the
	// keys scroll, and anything else is ignored rather than editing blind.
	if a.memoryEditorPreviewOnly() {
		page := max(a.memoryEditorBodyHeight()-1, 1)
		switch key {
		case "up", "k":
			e.previewTop--
		case "down", "j":
			e.previewTop++
		case "pgup":
			e.previewTop -= page
		case "pgdown", "space", " ":
			e.previewTop += page
		case "home", "g":
			e.previewTop = 0
		}
		return nil
	}

	switch key {
	case "ctrl+b":
		e.wrapInline("**")
		return nil
	case "alt+i":
		e.wrapInline("_")
		return nil
	case "alt+e":
		e.wrapInline("`")
		return nil
	case "alt+k":
		e.insertLink()
		return nil
	case "alt+1", "alt+2", "alt+3":
		level := int(key[len(key)-1] - '0')
		e.mapLine(func(line string) string { return toggleHeading(line, level) })
		return nil
	case "alt+t":
		e.mapLine(func(line string) string {
			if done, ok := toggleTaskDone(line); ok {
				return done
			}
			return toggleLineKind(line, lineTask)
		})
		return nil
	case "tab":
		e.mapLine(indentLine)
		return nil
	case "shift+tab":
		e.mapLine(outdentLine)
		return nil
	case "enter":
		// Only at the end of a line: splitting a list item in the middle is
		// an ordinary newline.
		line := e.currentLine()
		if e.area.Column() >= len([]rune(line)) {
			if insert, clear := continueList(line); clear {
				e.mapLine(func(string) string { return "" })
				return nil
			} else if insert != "" {
				e.apply(func() { e.area.InsertString("\n" + insert) })
				return nil
			}
		}
	}

	before := e.snapshot()
	var cmd tea.Cmd
	e.area, cmd = e.area.Update(msg)
	if e.area.Value() != before.value {
		kind := editOther
		if text := msg.Key().Text; text != "" && strings.TrimSpace(text) != "" {
			kind = editTyping
		}
		e.pushUndo(before, kind)
	} else if e.area.Line() != before.line || e.area.Column() != before.col {
		// Moving the cursor ends a run of typing, so the next character
		// starts a new undo step.
		e.lastKind = editNone
	}
	return cmd
}

// pasteIntoMemoryEditor puts a paste at the cursor as one undo step.
func (a *App) pasteIntoMemoryEditor(content string) {
	e := a.memEdit
	if e == nil || e.saving || a.memoryEditorPreviewOnly() {
		return
	}
	content = strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	e.discardArmed = false
	e.apply(func() { e.area.InsertString(content) })
}

func (a *App) toggleMemoryEditorScope() {
	e := a.memEdit
	if e.scope == scopeGlobal {
		e.scope = "project"
	} else {
		e.scope = scopeGlobal
	}
	e.status = "will apply to " + scopeLabel(e.scope) + " when saved"
}

// closeMemoryEditor leaves the editor and puts the manager back, which is
// where it was opened from.
func (a *App) closeMemoryEditor() tea.Cmd {
	a.memEdit = nil
	return a.memoriesOverlay()
}

// memoryEditorDoneMsg reports a save. On failure the editor stays open with
// the text intact: losing a long memory to a network error would be the
// worst thing this screen could do.
type memoryEditorDoneMsg struct {
	err    error
	status string
}

func (a *App) saveMemoryEditor() tea.Cmd {
	e := a.memEdit
	content := strings.TrimSpace(e.area.Value())
	if content == "" {
		e.status, e.statusErr = "nothing to save: the memory is empty", true
		return nil
	}
	if !e.dirty() {
		return a.closeMemoryEditor()
	}
	e.saving = true
	c, id, scope := a.client, e.id, e.scope
	scopeChanged := scope != e.saved.Scope
	return func() tea.Msg {
		if id == "" {
			saved, err := c.CreateMemory(a.ctx, content, scope)
			if err != nil {
				return memoryEditorDoneMsg{err: err}
			}
			return memoryEditorDoneMsg{status: "remembered for " + scopeLabel(saved.Scope)}
		}
		patch := client.MemoryPatch{Content: &content}
		if scopeChanged {
			patch.Scope = &scope
		}
		if _, err := c.UpdateMemory(a.ctx, id, patch); err != nil {
			return memoryEditorDoneMsg{err: err}
		}
		return memoryEditorDoneMsg{status: "memory updated"}
	}
}

// handleMemoryEditorDone finishes a save: back to the manager on success,
// back to the text on failure.
func (a *App) handleMemoryEditorDone(msg memoryEditorDoneMsg) tea.Cmd {
	e := a.memEdit
	if e == nil {
		return nil
	}
	e.saving = false
	if msg.err != nil {
		e.status, e.statusErr = "save failed: "+msg.err.Error(), true
		return nil
	}
	a.memEdit = nil
	status := msg.status
	return func() tea.Msg { return a.memoryRefresh(status, true) }
}

// memoryEditorExternalMsg carries the text back from $EDITOR.
type memoryEditorExternalMsg struct {
	content string
	err     error
}

// memoryEditorExternal hands the buffer to $EDITOR and takes back whatever
// was written. The file is read before it is removed.
func (a *App) memoryEditorExternal() tea.Cmd {
	e := a.memEdit
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	tmp, err := os.CreateTemp("", "gocode-memory-*.md")
	if err != nil {
		e.status, e.statusErr = err.Error(), true
		return nil
	}
	path := tmp.Name()
	_, writeErr := tmp.WriteString(e.area.Value())
	tmp.Close()
	if writeErr != nil {
		os.Remove(path)
		e.status, e.statusErr = writeErr.Error(), true
		return nil
	}
	// $EDITOR may carry arguments ("code --wait").
	fields := strings.Fields(editor)
	return tea.ExecProcess(exec.Command(fields[0], append(fields[1:], path)...), func(err error) tea.Msg {
		defer os.Remove(path)
		if err != nil {
			return memoryEditorExternalMsg{err: err}
		}
		content, readErr := os.ReadFile(path)
		return memoryEditorExternalMsg{content: string(content), err: readErr}
	})
}

func (a *App) handleMemoryEditorExternal(msg memoryEditorExternalMsg) tea.Cmd {
	e := a.memEdit
	if e == nil {
		return nil
	}
	if msg.err != nil {
		e.status, e.statusErr = "editor failed: "+msg.err.Error(), true
		return nil
	}
	content := strings.TrimRight(strings.ReplaceAll(msg.content, "\r\n", "\n"), "\n")
	e.apply(func() { e.setText(content, strings.Count(content, "\n"), 1<<30) })
	return nil
}

// memoryEditorMenu is the actions list (ctrl+o): every formatting command by
// name, with its key, so nothing has to be memorized and nothing depends on
// a terminal passing alt through.
func (a *App) memoryEditorMenu() {
	e := a.memEdit
	do := func(change func()) func() tea.Msg {
		return func() tea.Msg {
			if a.memEdit == e {
				change()
			}
			return nil
		}
	}
	line := func(rewrite func(string) string) func() tea.Msg {
		return do(func() { e.mapLine(rewrite) })
	}
	heading := func(level int) func() tea.Msg {
		return line(func(l string) string { return toggleHeading(l, level) })
	}
	kind := func(k lineKind) func() tea.Msg {
		return line(func(l string) string { return toggleLineKind(l, k) })
	}
	previewTitle := "Show preview"
	if a.memoryEditorSplit() || a.memoryEditorPreviewOnly() {
		previewTitle = "Hide preview"
	}
	scopeTitle := "Apply to every project"
	if e.scope == scopeGlobal {
		scopeTitle = "Apply to this project only"
	}
	a.openList("Editor actions", []overlayItem{
		{Label: "Bold", Value: "bold", Category: "Text", Footer: "ctrl+b", Action: do(func() { e.wrapInline("**") })},
		{Label: "Italic", Value: "italic", Category: "Text", Footer: "alt+i", Action: do(func() { e.wrapInline("_") })},
		{Label: "Inline code", Value: "code", Category: "Text", Footer: "alt+e", Action: do(func() { e.wrapInline("`") })},
		{Label: "Strikethrough", Value: "strike", Category: "Text", Action: do(func() { e.wrapInline("~~") })},
		{Label: "Link", Value: "link", Category: "Text", Footer: "alt+k", Action: do(e.insertLink)},

		{Label: "Heading 1", Value: "h1", Category: "Line", Footer: "alt+1", Action: heading(1)},
		{Label: "Heading 2", Value: "h2", Category: "Line", Footer: "alt+2", Action: heading(2)},
		{Label: "Heading 3", Value: "h3", Category: "Line", Footer: "alt+3", Action: heading(3)},
		{Label: "Bullet list", Value: "bullet", Category: "Line", Action: kind(lineBullet)},
		{Label: "Numbered list", Value: "numbered", Category: "Line", Action: kind(lineNumbered)},
		{Label: "Task", Value: "task", Category: "Line", Footer: "alt+t", Action: kind(lineTask)},
		{Label: "Quote", Value: "quote", Category: "Line", Action: kind(lineQuote)},
		{Label: "Indent", Value: "indent", Category: "Line", Footer: "tab", Action: line(indentLine)},
		{Label: "Outdent", Value: "outdent", Category: "Line", Footer: "shift+tab", Action: line(outdentLine)},

		{Label: "Code block", Value: "fence", Category: "Insert", Action: do(func() { e.insertBlock("```\n\n```", 1) })},
		{Label: "Horizontal rule", Value: "rule", Category: "Insert", Action: do(func() { e.insertBlock("---\n", 0) })},
		{Label: "Table", Value: "table", Category: "Insert", Action: do(func() {
			e.insertBlock("| Column | Column |\n| --- | --- |\n|  |  |", 0)
		})},

		{Label: "Save", Value: "save", Category: "Memory", Footer: "ctrl+s", Action: func() tea.Msg {
			if a.memEdit != e {
				return nil
			}
			return a.saveMemoryEditor()
		}},
		{Label: scopeTitle, Value: "scope", Category: "Memory", Footer: "ctrl+g", Action: do(a.toggleMemoryEditorScope)},
		{Label: previewTitle, Value: "preview", Category: "Memory", Footer: "ctrl+p", Action: do(a.toggleMemoryEditorPreview)},
		{Label: "Undo", Value: "undo", Category: "Memory", Footer: "ctrl+z", Action: do(func() { e.undoStep() })},
		{Label: "Redo", Value: "redo", Category: "Memory", Footer: "ctrl+y", Action: do(func() { e.redoStep() })},
		{Label: "Open in $EDITOR", Value: "external", Category: "Memory", Action: func() tea.Msg {
			if a.memEdit != e {
				return nil
			}
			return a.memoryEditorExternal()
		}},
	})
	a.overlay.SetPlaceholder("Search actions...")
}

// --- view --------------------------------------------------------------------

// memoryEditorBodyHeight is the rows between the two rules: everything but
// the header, the rules and the hint row.
func (a *App) memoryEditorBodyHeight() int {
	return max(a.height-4, 1)
}

// memoryEditorSplit reports whether editor and preview sit side by side.
func (a *App) memoryEditorSplit() bool {
	return a.memEdit.preview && a.width >= memoryEditorSplitMin
}

// memoryEditorPreviewOnly reports whether the preview has replaced the
// editor (the narrow-terminal form of the preview).
func (a *App) memoryEditorPreviewOnly() bool {
	return a.memEdit.reading && a.width < memoryEditorSplitMin
}

// toggleMemoryEditorPreview is ctrl+p: wide, it shows or hides the pane
// beside the editor; narrow, it switches between editing and reading.
func (a *App) toggleMemoryEditorPreview() {
	e := a.memEdit
	if a.width >= memoryEditorSplitMin {
		e.preview = !e.preview
	} else {
		e.reading = !e.reading
	}
	e.previewTop = 0
}

func (a *App) viewMemoryEditor() string {
	e := a.memEdit
	st := a.styles()
	inner := max(a.width-2, 20)
	bodyH := a.memoryEditorBodyHeight()
	rule := lipgloss.NewStyle().Foreground(a.theme.Border).Render(strings.Repeat("─", inner))

	// Header: what this is and where it applies on the left, the state of
	// the buffer on the right.
	title := "New memory"
	if e.id != "" {
		title = "Edit memory"
	}
	left := st.Text.Bold(true).Render(title) + st.Muted.Render(" · "+scopeLabel(e.scope))
	if e.saved.Pinned {
		left += st.Muted.Render(" · pinned")
	}
	if e.saved.Disabled {
		left += st.Muted.Render(" · muted")
	}
	value := e.area.Value()
	right := fmt.Sprintf("Ln %d, Col %d · %s · %s",
		e.area.Line()+1, e.area.Column()+1,
		plural(wordCount(value), "word"), plural(len([]rune(value)), "char"))
	rightStyled := st.Muted.Render(right)
	if e.dirty() {
		rightStyled = st.Warning.Render("● modified") + st.Muted.Render("  "+right)
	}
	header := splitRow(inner, left, rightStyled, 2)
	if lipgloss.Width(header) > inner {
		header = truncateRunes(left, inner)
	}

	var body []string
	switch {
	case a.memoryEditorSplit():
		editorW := inner / 2
		previewW := inner - editorW - 3
		editor := a.memoryEditorPane(editorW, bodyH)
		preview := a.memoryPreviewPane(previewW, bodyH, true)
		sep := lipgloss.NewStyle().Foreground(a.theme.Border).Render(" │ ")
		for i := 0; i < bodyH; i++ {
			body = append(body, editor[i]+sep+preview[i])
		}
	case a.memoryEditorPreviewOnly():
		body = a.memoryPreviewPane(inner, bodyH, false)
	default:
		body = a.memoryEditorPane(inner, bodyH)
	}

	lines := append([]string{header, rule}, body...)
	lines = append(lines, rule, a.memoryEditorHints(inner))
	return a.frame(strings.Join(lines, "\n"))
}

// memoryEditorPane renders the textarea into exactly height rows of exactly
// width cells.
func (a *App) memoryEditorPane(width, height int) []string {
	e := a.memEdit
	e.area.SetWidth(width)
	e.area.SetHeight(height)
	rows := strings.Split(e.area.View(), "\n")
	if !e.area.HasSelection() {
		rows = a.highlightEditorRows(rows, e.area.Value(), e.area.Line())
	}
	return fitRows(rows, width, height)
}

// memoryPreviewPane renders the markdown as the timeline would show it.
// Beside the editor it follows the cursor; on its own it scrolls with the
// keys.
func (a *App) memoryPreviewPane(width, height int, follow bool) []string {
	e := a.memEdit
	value := strings.TrimSpace(e.area.Value())
	if value == "" {
		return fitRows([]string{a.styles().Muted.Render("Nothing to preview yet.")}, width, height)
	}
	rendered := a.memoryPreviewRows(value, width)
	top := 0
	if overflow := len(rendered) - height; overflow > 0 {
		if follow {
			// Proportional: the rendered text has different line breaks
			// than the source, so there is no exact row to map to.
			if last := e.area.LineCount() - 1; last > 0 {
				top = overflow * e.area.Line() / last
			}
		} else {
			e.previewTop = min(max(e.previewTop, 0), overflow)
			top = e.previewTop
		}
		rendered = rendered[top:]
	} else {
		e.previewTop = 0
	}
	return fitRows(rendered, width, height)
}

// memoryPreviewRows renders the memory exactly as a session renders an
// assistant message — through assistantTextBlockAt, the timeline's own text
// block — for a pane of the given width.
//
// The result is kept until the text, the width or the render epoch (theme)
// changes. View runs on every frame, including the cursor's blink, and a
// markdown pass per frame is the cost the timeline goes out of its way not to
// pay (§16).
func (a *App) memoryPreviewRows(value string, width int) []string {
	e := a.memEdit
	if e.previewRows != nil && e.previewText == value && e.previewWidth == width && e.previewEpoch == a.renderEpoch {
		return e.previewRows
	}
	// The block reaches contentWidth-1, so a pane of width cells is a
	// column of width+1.
	block := a.assistantTextBlockAt(value, width+1)
	e.previewRows = strings.Split(strings.Trim(block, "\n"), "\n")
	e.previewText, e.previewWidth, e.previewEpoch = value, width, a.renderEpoch
	return e.previewRows
}

// fitRows makes a block exactly height rows of exactly width cells:
// truncated or padded, never wrapped.
func fitRows(rows []string, width, height int) []string {
	out := make([]string, height)
	for i := range out {
		row := ""
		if i < len(rows) {
			row = strings.ReplaceAll(rows[i], "\t", "    ")
		}
		if lipgloss.Width(row) > width {
			row = truncateRunes(row, width)
		}
		out[i] = padPlain(row, width)
	}
	return out
}

// memoryEditorHints is the bottom row: a status message when there is one,
// otherwise the live keys, dropped from the end until they fit.
func (a *App) memoryEditorHints(width int) string {
	e := a.memEdit
	st := a.styles()
	switch {
	case e.saving:
		return st.Muted.Render("Saving…")
	case e.discardArmed:
		return st.Warning.Render("Unsaved changes.") + " " +
			a.hintPair("esc", "discard them") + "  " + a.hintPair("ctrl+s", "save")
	case e.status != "" && e.statusErr:
		return st.Error.Render(truncateRunes(e.status, width))
	case e.status != "":
		return st.Muted.Render(truncateRunes(e.status, width))
	}
	pairs := [][2]string{{"ctrl+s", "save"}, {"esc", "close"}, {"ctrl+o", "actions"}}
	if a.memoryEditorPreviewOnly() {
		pairs = append(pairs, [2]string{"ctrl+p", "edit"}, [2]string{"↑↓", "scroll"})
	} else {
		pairs = append(pairs,
			[2]string{"ctrl+p", "preview"}, [2]string{"ctrl+g", "scope"},
			[2]string{"ctrl+b", "bold"}, [2]string{"ctrl+z", "undo"}, [2]string{"tab", "indent"})
	}
	for len(pairs) > 2 {
		plain := 0
		for _, p := range pairs {
			plain += lipgloss.Width(p[0]) + 1 + lipgloss.Width(p[1]) + 2
		}
		if plain-2 <= width {
			break
		}
		pairs = pairs[:len(pairs)-1]
	}
	var out []string
	for _, p := range pairs {
		out = append(out, a.hintPair(p[0], p[1]))
	}
	return strings.Join(out, "  ")
}

// memoryEditorWheel is the mouse wheel: three rows a notch, like the timeline.
func (a *App) memoryEditorWheel(up bool) {
	e := a.memEdit
	for i := 0; i < 3; i++ {
		switch {
		case a.memoryEditorPreviewOnly() && up:
			e.previewTop--
		case a.memoryEditorPreviewOnly():
			e.previewTop++
		case up:
			e.area.CursorUp()
		default:
			e.area.CursorDown()
		}
	}
}
