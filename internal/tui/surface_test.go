package tui

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"

	"github.com/langazov/gocode-go/internal/tui/client"
)

func paintedApp(t testing.TB) *App {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	app := New(context.Background(), client.New("http://example.invalid"), "gocode-dark")
	app.width, app.height = 100, 30
	app.view = viewChat
	app.active = &client.Session{ID: "ses_1", Title: "Surface"}
	app.timeline = []client.Message{{
		ID: "msg_a", SessionID: "ses_1", Type: "user", Seq: 0,
		Data: json.RawMessage(`{"text":"hello ┃ 你好"}`),
	}}
	return app
}

// Every cell of the frame carries the theme's colors, so nothing is left to
// the terminal's own defaults: each line is the full width, there is one
// line per row, and no cell is reachable in the "default background" state.
func TestFramePaintsEveryCell(t *testing.T) {
	app := paintedApp(t)
	bg, _ := sgrColor(app.theme.Background, 48)
	fg, _ := sgrColor(app.theme.Text, 38)
	base := "\x1b[" + fg + ";" + bg + "m"

	lines := strings.Split(app.View(), "\n")
	if len(lines) != app.height {
		t.Fatalf("frame has %d lines, want %d", len(lines), app.height)
	}
	for i, line := range lines {
		if w := lipgloss.Width(line); w != app.width {
			t.Fatalf("line %d is %d cells, want %d: %q", i, w, app.width, line)
		}
		if !strings.HasPrefix(line, base) {
			t.Fatalf("line %d does not start in the base colors: %q", i, line)
		}
		// After every reset the base colors must come straight back, and the
		// default-color parameters must not survive.
		rest := line
		for {
			at := strings.Index(rest, "\x1b[m")
			if at < 0 {
				break
			}
			rest = rest[at+3:]
			if rest != "" && !strings.HasPrefix(rest, base) {
				t.Fatalf("line %d: a reset is not followed by the base colors: %q", i, line)
			}
		}
		for _, param := range sgrParams(line) {
			if param == "39" || param == "49" || param == "0" {
				t.Fatalf("line %d still uses a terminal-default color (SGR %s): %q", i, param, line)
			}
		}
	}
}

// sgrParams lists the standalone SGR parameters of a line, skipping the
// arguments of extended colors.
func sgrParams(line string) []string {
	var out []string
	for {
		at := strings.Index(line, "\x1b[")
		if at < 0 {
			return out
		}
		line = line[at+2:]
		end := strings.IndexByte(line, 'm')
		if end < 0 {
			return out
		}
		fields := strings.Split(line[:end], ";")
		for i := 0; i < len(fields); i++ {
			if (fields[i] == "38" || fields[i] == "48") && i+1 < len(fields) {
				if fields[i+1] == "2" {
					i += 4
				} else {
					i += 2
				}
				continue
			}
			out = append(out, fields[i])
		}
		line = line[end+1:]
	}
}

func TestPaintSGR(t *testing.T) {
	fg, bg := "38;2;1;2;3", "48;2;4;5;6"
	base := "\x1b[" + fg + ";" + bg + "m"
	cases := map[string]string{
		"":                 "\x1b[m" + base,
		"0":                "\x1b[m" + base,
		"1":                "\x1b[1m",
		"39":               "\x1b[" + fg + "m",
		"39;49":            "\x1b[" + fg + ";" + bg + "m",
		"0;1":              "\x1b[0;" + fg + ";" + bg + ";1m",
		"38;2;0;49;39":     "\x1b[38;2;0;49;39m", // channel values, not parameters
		"1;48;5;0":         "\x1b[1;48;5;0m",
		"38;2;9;9;9;49;22": "\x1b[38;2;9;9;9;" + bg + ";22m",
	}
	for in, want := range cases {
		if got := paintSGR(in, fg, bg, base); got != want {
			t.Errorf("paintSGR(%q) = %q, want %q", in, got, want)
		}
	}
}

// The pass counts cells itself; it has to agree with the measurer everything
// else uses, or the padding is off by the difference.
func TestCellWidthAgreesWithLipgloss(t *testing.T) {
	for _, text := range []string{"", "plain ascii", "┃ ▣ ● ○ ❯ → ← ↑ ↓ … · △ ⌕ ⠙ ▄█▀", "你好 world", "café naïve", "✓ done"} {
		if got, want := cellWidth(text), lipgloss.Width(text); got != want {
			t.Errorf("cellWidth(%q) = %d, lipgloss.Width = %d", text, got, want)
		}
	}
}

// A theme with no background is deliberately transparent: the terminal's
// own background (or wallpaper) is the surface, and nothing is painted.
func TestTransparentThemeIsNotPainted(t *testing.T) {
	app := paintedApp(t)
	app.theme.Background = lipgloss.NoColor{}
	in := "a\x1b[mb"
	if got := app.paintFrame(in); got != in {
		t.Fatalf("transparent theme was painted: %q", got)
	}
}

// The terminal's default colors are the user's; the program must not set them.
func TestViewDoesNotSetTerminalColors(t *testing.T) {
	v := program{app: paintedApp(t)}.View()
	if v.BackgroundColor != nil || v.ForegroundColor != nil {
		t.Fatalf("terminal default colors are set: bg=%v fg=%v", v.BackgroundColor, v.ForegroundColor)
	}
}

func BenchmarkPaintFrame(b *testing.B) {
	app := paintedApp(b)
	app.width, app.height = 200, 60
	frame := app.currentFrame()
	b.SetBytes(int64(len(frame)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = app.paintFrame(frame)
	}
}
