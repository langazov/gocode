package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/langazov/gocode-go/internal/tui/client"
)

func TestContinueList(t *testing.T) {
	cases := []struct {
		line, insert string
		clear        bool
	}{
		{"plain text", "", false},
		{"- item", "- ", false},
		{"  * nested", "  * ", false},
		{"3. third", "4. ", false},
		{"9) ninth", "10) ", false},
		{"- [x] done", "- [ ] ", false},
		{"> quoted", "> ", false},
		{"- ", "", true},
		{"  2. ", "", true},
		{"- [ ] ", "", true},
	}
	for _, c := range cases {
		insert, clear := continueList(c.line)
		if insert != c.insert || clear != c.clear {
			t.Errorf("continueList(%q) = (%q, %v), want (%q, %v)", c.line, insert, clear, c.insert, c.clear)
		}
	}
}

func TestLineFormatting(t *testing.T) {
	cases := []struct {
		name, got, want string
	}{
		{"bullet on", toggleLineKind("text", lineBullet), "- text"},
		{"bullet off", toggleLineKind("- text", lineBullet), "text"},
		{"bullet to numbered", toggleLineKind("- text", lineNumbered), "1. text"},
		{"task keeps indent", toggleLineKind("  text", lineTask), "  - [ ] text"},
		{"task from bullet", toggleLineKind("- text", lineTask), "- [ ] text"},
		{"quote", toggleLineKind("text", lineQuote), "> text"},
		{"heading on", toggleHeading("text", 2), "## text"},
		{"heading off", toggleHeading("## text", 2), "text"},
		{"heading level change", toggleHeading("# text", 3), "### text"},
		{"heading replaces bullet", toggleHeading("- text", 1), "# text"},
		{"indent", indentLine("- a"), "  - a"},
		{"outdent", outdentLine("  - a"), "- a"},
		{"outdent at margin", outdentLine("- a"), "- a"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, c.got, c.want)
		}
	}
	if got, ok := toggleTaskDone("- [ ] ship"); !ok || got != "- [x] ship" {
		t.Errorf("toggleTaskDone = %q, %v", got, ok)
	}
	if got, ok := toggleTaskDone("- [x] ship"); !ok || got != "- [ ] ship" {
		t.Errorf("toggleTaskDone back = %q, %v", got, ok)
	}
	if _, ok := toggleTaskDone("- ship"); ok {
		t.Error("a plain bullet is not a task")
	}
}

func editorApp(t *testing.T, content string) *App {
	t.Helper()
	app := newTestApp(t, "http://example.invalid")
	app.width, app.height = 120, 30
	app.openMemoryEditor(client.Memory{ID: "mem_1", Scope: "project", Content: content})
	return app
}

func editorKey(app *App, name string) {
	var msg tea.KeyMsg
	switch name {
	case "enter":
		msg = tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		msg = tea.KeyPressMsg{Code: tea.KeyEscape}
	case "tab":
		msg = tea.KeyPressMsg{Code: tea.KeyTab}
	case "shift+tab":
		msg = tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	default:
		if rest, ok := strings.CutPrefix(name, "ctrl+"); ok {
			msg = tea.KeyPressMsg{Code: []rune(rest)[0], Mod: tea.ModCtrl}
		} else if rest, ok := strings.CutPrefix(name, "alt+"); ok {
			msg = tea.KeyPressMsg{Code: []rune(rest)[0], Mod: tea.ModAlt}
		}
	}
	app.handleKey(msg)
}

// A memory can be more than one line, and enter keeps a list going.
func TestMemoryEditorMultilineAndLists(t *testing.T) {
	app := editorApp(t, "")
	editorType(t, app, "Rules:\n- first\nsecond\n\nafter")
	// The second enter lands on an empty "- " item, which ends the list:
	// the marker goes and the cursor stays on that line.
	if got, want := app.memEdit.area.Value(), "Rules:\n- first\n- second\nafter"; got != want {
		t.Fatalf("value = %q, want %q", got, want)
	}

	app = editorApp(t, "")
	editorType(t, app, "1. one\ntwo")
	editorKey(app, "tab")
	if got, want := app.memEdit.area.Value(), "1. one\n  2. two"; got != want {
		t.Fatalf("value = %q, want %q", got, want)
	}
	editorKey(app, "shift+tab")
	if got, want := app.memEdit.area.Value(), "1. one\n2. two"; got != want {
		t.Fatalf("after outdent = %q, want %q", got, want)
	}
}

func TestMemoryEditorFormattingKeys(t *testing.T) {
	app := editorApp(t, "")
	editorKey(app, "ctrl+b")
	editorType(t, app, "bold")
	if got, want := app.memEdit.area.Value(), "**bold**"; got != want {
		t.Fatalf("bold = %q, want %q (the cursor should sit between the markers)", got, want)
	}

	app = editorApp(t, "title")
	editorKey(app, "alt+2")
	if got := app.memEdit.area.Value(); got != "## title" {
		t.Fatalf("heading = %q", got)
	}
	editorType(t, app, "!")
	if got := app.memEdit.area.Value(); got != "## title!" {
		t.Fatalf("the cursor moved off the end of the line: %q", got)
	}

	app = editorApp(t, "ship it")
	editorKey(app, "alt+t")
	editorKey(app, "alt+t")
	if got := app.memEdit.area.Value(); got != "- [x] ship it" {
		t.Fatalf("task = %q, want a ticked task", got)
	}
}

// Typing a word is one undo step; a formatting action is another.
func TestMemoryEditorUndoRedo(t *testing.T) {
	app := editorApp(t, "")
	editorType(t, app, "hello")
	editorKey(app, "alt+1")
	if got := app.memEdit.area.Value(); got != "# hello" {
		t.Fatalf("value = %q", got)
	}
	editorKey(app, "ctrl+z")
	if got := app.memEdit.area.Value(); got != "hello" {
		t.Fatalf("after undo = %q, want the heading removed", got)
	}
	editorKey(app, "ctrl+z")
	if got := app.memEdit.area.Value(); got != "" {
		t.Fatalf("after second undo = %q, want the typed word removed in one step", got)
	}
	editorKey(app, "ctrl+y")
	editorKey(app, "ctrl+y")
	if got := app.memEdit.area.Value(); got != "# hello" {
		t.Fatalf("after redo = %q", got)
	}
}

// esc must not throw away edits on one press.
func TestMemoryEditorEscConfirmsDiscard(t *testing.T) {
	app := editorApp(t, "original")
	editorKey(app, "esc")
	if app.memEdit != nil {
		t.Fatal("esc on an unmodified memory should close the editor")
	}

	app = editorApp(t, "original")
	editorType(t, app, " and more")
	editorKey(app, "esc")
	if app.memEdit == nil || !app.memEdit.discardArmed {
		t.Fatal("the first esc on a modified memory must only arm the discard")
	}
	if !strings.Contains(stripANSI(app.View()), "Unsaved changes") {
		t.Error("the armed discard is not announced")
	}
	editorType(t, app, "!")
	if app.memEdit.discardArmed {
		t.Fatal("typing should disarm the discard")
	}
	editorKey(app, "esc")
	editorKey(app, "esc")
	if app.memEdit != nil {
		t.Fatal("the second esc should discard and close")
	}
}

// A failed save keeps the editor and the text.
func TestMemoryEditorKeepsTextWhenSaveFails(t *testing.T) {
	app := editorApp(t, "")
	editorType(t, app, "long careful text")
	app.memEdit.saving = true
	app.Update(memoryEditorDoneMsg{err: errString("server unreachable")})

	if app.memEdit == nil || app.memEdit.area.Value() != "long careful text" {
		t.Fatal("a failed save must leave the editor open with its text")
	}
	if !strings.Contains(stripANSI(app.View()), "save failed: server unreachable") {
		t.Error("the failure is not shown")
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// The frame is the full screen at every size: split with the preview when
// wide, one pane when narrow.
func TestMemoryEditorLayout(t *testing.T) {
	for _, size := range [][2]int{{140, 40}, {100, 30}, {80, 24}, {50, 12}} {
		app := editorApp(t, "# Deploy\n\n- never push to main\n- run `make check`")
		app.width, app.height = size[0], size[1]
		lines := strings.Split(app.View(), "\n")
		if len(lines) != size[1] {
			t.Fatalf("%dx%d: %d rows", size[0], size[1], len(lines))
		}
		for i, line := range lines {
			if w := lipgloss.Width(line); w != size[0] {
				t.Fatalf("%dx%d: row %d is %d cells: %q", size[0], size[1], i, w, stripANSI(line))
			}
		}
		view := stripANSI(app.View())
		if !strings.Contains(view, "Edit memory") || !strings.Contains(view, "ctrl+s save") {
			t.Fatalf("%dx%d: header or hints missing:\n%s", size[0], size[1], view)
		}
		split := strings.Contains(view, " │ ")
		if want := size[0] >= memoryEditorSplitMin; split != want {
			t.Fatalf("%dx%d: split = %v, want %v", size[0], size[1], split, want)
		}
	}
}

// ctrl+o lists every action; picking one applies it to the editor behind.
func TestMemoryEditorActionsMenu(t *testing.T) {
	app := editorApp(t, "note")
	editorKey(app, "ctrl+o")
	if app.overlay == nil || app.overlay.Title != "Editor actions" {
		t.Fatal("ctrl+o did not open the actions menu")
	}
	app.overlay.SelectValue("quote")
	item, _ := app.overlay.SelectedItem()
	driveCmd(t, app, app.activateItem(item))
	if app.overlay != nil {
		t.Fatal("the menu should close after an action")
	}
	if got := app.memEdit.area.Value(); got != "> note" {
		t.Fatalf("value = %q, want the line quoted", got)
	}
}

// A multi-line memory is titled by its first line in the manager, not
// flattened into a row of markdown syntax.
func TestMemoryTitle(t *testing.T) {
	cases := map[string]string{
		"use tabs":                             "use tabs",
		"  spaced   out  ":                     "spaced out",
		"## Deploy rules\n\n- one\n- two":      "Deploy rules  (+2 lines)",
		"- [ ] first thing\nsecond line of it": "first thing  (+1 line)",
		"":                                     "",
	}
	for content, want := range cases {
		if got := memoryTitle(content); got != want {
			t.Errorf("memoryTitle(%q) = %q, want %q", content, got, want)
		}
	}
}

// The source pane is colored as markdown, except the line being edited,
// which is left as the textarea drew it so the cursor survives.
func TestMemoryEditorHighlightsSource(t *testing.T) {
	app := editorApp(t, "# Title\n\nplain `code` here\n- item\nlast")
	view := app.View()
	plain := stripANSI(view)
	for _, want := range []string{"# Title", "plain `code` here", "- item", "last"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("highlighting changed the text, missing %q:\n%s", want, plain)
		}
	}
	primary, _ := sgrColor(app.theme.Primary, 38)
	if !strings.Contains(view, primary+"m# Title") && !strings.Contains(view, primary+";") {
		t.Error("the heading is not in the accent color")
	}
	code, _ := sgrColor(app.theme.Success, 38)
	if !strings.Contains(view, code+"m`code`") {
		t.Errorf("inline code is not colored")
	}
}

// On a narrow terminal the editor opens for editing; the preview is a mode
// to switch into, not what covers the text on arrival.
func TestMemoryEditorNarrowOpensEditing(t *testing.T) {
	app := editorApp(t, "# Title")
	app.width, app.height = 80, 24
	if app.memoryEditorPreviewOnly() {
		t.Fatal("a narrow editor must not open in the preview")
	}
	editorType(t, app, "!")
	if got := app.memEdit.area.Value(); got != "# Title!" {
		t.Fatalf("typing did not reach the buffer: %q", got)
	}
	editorKey(app, "ctrl+p")
	if !app.memoryEditorPreviewOnly() {
		t.Fatal("ctrl+p should switch to the preview")
	}
	editorType(t, app, "x")
	if got := app.memEdit.area.Value(); got != "# Title!" {
		t.Fatalf("typing while reading edited the text blind: %q", got)
	}
}

// The preview is the session's own text block, not a second markdown path:
// what it shows is what assistantTextBlockAt produces for the same column.
func TestMemoryEditorPreviewIsTheSessionRenderer(t *testing.T) {
	content := "# Deploy\n\nRun `make check` **first**.\n\n- one\n- two\n\n```go\nfmt.Println(\"hi\")\n```"
	app := editorApp(t, content)
	app.width, app.height = 140, 40

	const width = 60
	got := strings.Join(app.memoryPreviewRows(content, width), "\n")
	want := strings.Trim(app.assistantTextBlockAt(content, width+1), "\n")
	if got != want {
		t.Fatalf("preview differs from the session text block:\n got %q\nwant %q", got, want)
	}
	for i, row := range strings.Split(got, "\n") {
		if w := lipgloss.Width(row); w > width {
			t.Errorf("preview row %d is %d cells, wider than the %d-cell pane", i, w, width)
		}
	}

	// Rendered once per change, not once per frame.
	first := app.memoryPreviewRows(content, width)
	second := app.memoryPreviewRows(content, width)
	if &first[0] != &second[0] {
		t.Error("an unchanged preview was rendered again")
	}
	if third := app.memoryPreviewRows(content+"\n\nmore", width); &third[0] == &first[0] {
		t.Error("a changed memory reused the stale preview")
	}
	app.invalidateRenderCache()
	if fourth := app.memoryPreviewRows(content+"\n\nmore", width); len(fourth) == 0 {
		t.Error("no preview after a theme change")
	}
}
