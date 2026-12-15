package tui

import (
	"encoding/json"
	"fmt"
	"image/color"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/langazov/gocode-go/internal/tui/client"
)

// The sessions dialog opens from the cached list and a refresh lands behind
// it. The rows used to stay as they were at open, and the list itself was
// only loaded at boot, so a session created in this run was missing from
// /sessions until a restart.
func TestSessionsDialogRefreshesWhenListLands(t *testing.T) {
	app := newTestApp(t, "http://example.invalid")
	app.width, app.height = 120, 40
	app.sessionsOverlay()
	if app.overlay.HasItems() {
		t.Fatal("precondition: the cached list is empty")
	}

	app.Update(sessionsMsg{sessions: []client.Session{
		{ID: "ses_new", Title: "Created after boot"},
		{ID: "ses_child", Title: "Subagent", ParentID: "ses_new"},
	}})

	items := app.overlay.Items()
	if len(items) != 1 || items[0].Value != "ses_new" {
		t.Fatalf("items after refresh = %+v, want the one top-level session", items)
	}
}

// A list landing while some other dialog is open must leave that dialog alone.
func TestSessionsRefreshLeavesOtherDialogsAlone(t *testing.T) {
	app := newTestApp(t, "http://example.invalid")
	app.width, app.height = 120, 40
	app.sessionsOverlay()
	app.closeOverlay()
	app.openList("Other", []overlayItem{{Label: "row", Value: "row"}})

	app.Update(sessionsMsg{sessions: []client.Session{{ID: "ses_new", Title: "New"}}})

	if items := app.overlay.Items(); len(items) != 1 || items[0].Value != "row" {
		t.Fatalf("unrelated dialog's rows were replaced: %+v", items)
	}
}

// "/mod" must select /models, not a command whose description happens to
// mention the word.
func TestAutocompleteRanksNameMatchesFirst(t *testing.T) {
	state := autocompleteState{kind: autocompleteSlash, all: []autocompleteItem{
		{display: "/configure-gocode", description: "Configure gocode: config files, models, agents"},
		{display: "/remodel", description: "Something else"},
		{display: "/models", description: "Switch model"},
	}}
	state.filter("mod")

	var got []string
	for _, item := range state.items {
		got = append(got, item.display)
	}
	want := []string{"/models", "/remodel", "/configure-gocode"}
	if len(got) != len(want) {
		t.Fatalf("items = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("items = %v, want %v", got, want)
		}
	}
	if state.selected != 0 {
		t.Fatalf("selected = %d, want the best match", state.selected)
	}
}

// ctrl+o is the keyboard route to collapsed tool output, which was reachable
// only by clicking its summary row. A click still toggles one block against
// whatever the session-wide state is.
func TestCtrlOExpandsAndCollapsesAllToolOutput(t *testing.T) {
	app := newTestApp(t, "http://example.invalid")
	app.width, app.height = 100, 30
	app.view = viewChat
	state := &toolState{
		Status: "done",
		Input:  map[string]any{"command": "seq"},
		Output: "line 0\nline 1\nline 2",
	}
	render := func() string {
		got, _ := app.toolRow(client.Message{}, "t1", "bash", state)
		return got
	}
	if got := render(); strings.Contains(got, "line 2") || !strings.Contains(got, "ctrl+o expands") {
		t.Fatalf("collapsed block should hide its tail and name the key, got %q", got)
	}

	app.handleKey(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	if got := render(); !strings.Contains(got, "line 2") {
		t.Fatalf("ctrl+o should expand the block, got %q", got)
	}

	// One block clicked shut while everything else is open.
	app.expandedToolOutput["t1"] = true
	if got := render(); strings.Contains(got, "line 2") {
		t.Fatalf("a per-block toggle should collapse just that block, got %q", got)
	}

	app.handleKey(tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl})
	if got := render(); strings.Contains(got, "line 2") {
		t.Fatalf("second ctrl+o should collapse everything, got %q", got)
	}
	if len(app.expandedToolOutput) != 0 {
		t.Fatal("ctrl+o should drop per-block exceptions")
	}
}

// /help lists the keys the chat view answers. It used to be one sentence
// pointing at ctrl+p, which names actions but none of the scroll, edit or
// interrupt keys.
func TestHelpListsKeyBindings(t *testing.T) {
	app := newTestApp(t, "http://example.invalid")
	app.width, app.height = 120, 200 // tall enough that nothing is scrolled off
	app.openHelpDialog("Help", helpLines())
	panel, _ := app.overlayPanel()
	for _, want := range []string{"Timeline", "ctrl+o", "pgup / pgdown", "esc esc", "Switch session"} {
		if !strings.Contains(panel, want) {
			t.Errorf("help panel is missing %q", want)
		}
	}
	for _, row := range helpLines() {
		if w := lipgloss.Width(row); w > 54 {
			t.Errorf("help row %q is %d cells; rows truncate, they do not wrap", row, w)
		}
	}
}

// Without color, an accent background (the selected row) becomes reverse
// video and muted text becomes faint, so both still read; every color goes.
func TestMonoFrameKeepsSelectionAndMutedReadable(t *testing.T) {
	app := newTestApp(t, "http://example.invalid")
	selected := lipgloss.NewStyle().Bold(true).
		Foreground(app.theme.SelectedListItemText).Background(app.theme.Primary).Render("row")
	muted := lipgloss.NewStyle().Foreground(app.theme.TextMuted).Background(app.theme.BackgroundPanel).Render("hint")
	plain := lipgloss.NewStyle().Foreground(app.theme.Text).Render("text")

	// The compositor's form: style changes with no reset in between.
	p, m, panel := rgbParams(app.theme.Primary), rgbParams(app.theme.TextMuted), rgbParams(app.theme.BackgroundPanel)
	running := "\x1b[1;48;2;" + p + "mS\x1b[38;2;" + m + ";48;2;" + panel + "mearch\x1b[39mtail\x1b[m"
	if got, want := app.monoFrame(running), "\x1b[1;7mS\x1b[27;2mearch\x1b[22;1mtail\x1b[m"; got != want {
		t.Errorf("running styles: got %q, want %q", got, want)
	}

	got := app.monoFrame(selected + " " + muted + " " + plain + "\x1b[7mdrag\x1b[27m")

	if strings.Contains(got, "38;") || strings.Contains(got, "48;") {
		t.Fatalf("colors survived: %q", got)
	}
	for _, want := range []string{"\x1b[1;7mrow", "\x1b[2mhint", "text", "\x1b[7mdrag\x1b[27m"} {
		if !strings.Contains(got, want) {
			t.Errorf("mono frame %q is missing %q", got, want)
		}
	}
}

// A dialog has no border: its edge is its background. Without color it is
// drawn over a cleared screen so the view behind cannot run into it.
func TestMonoDialogSitsOnBlankBackdrop(t *testing.T) {
	app := newTestApp(t, "http://example.invalid")
	app.width, app.height = 100, 30
	app.view = viewChat
	app.active = &client.Session{ID: "ses_1", Title: "Behind The Dialog"}
	app.timeline = []client.Message{{
		ID: "msg_a", SessionID: "ses_1", Type: "user", Seq: 0,
		Data: json.RawMessage(`{"text":"text behind the dialog"}`),
	}}
	if !strings.Contains(app.View(), "text behind the dialog") {
		t.Fatal("precondition: the chat shows the message")
	}
	app.mono = true
	app.openHelpDialog("Help", helpLines())

	view := app.View()
	if strings.Contains(view, "text behind the dialog") {
		t.Fatal("the chat must not show behind a dialog in monochrome")
	}
	if !strings.Contains(view, "Help") {
		t.Fatal("the dialog itself must render")
	}
	if strings.Contains(view, "38;2") || strings.Contains(view, "48;2") {
		t.Fatal("monochrome frame still carries color")
	}
}

func rgbParams(c color.Color) string {
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("%d;%d;%d", r>>8, g>>8, b>>8)
}
