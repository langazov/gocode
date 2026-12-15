package tui

import (
	"image/color"
	"strconv"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// paintFrame gives every cell of a finished frame an explicit background and
// foreground, so the frame looks the same whatever the terminal's own default
// colors are.
//
// No component fills the whole screen: the gaps between blocks, the row
// after a styled span's reset, home's empty space, are all cells nothing
// painted. They used to be covered by setting the *terminal's* default
// colors to the theme's (OSC 10/11). That is not something a program can
// rely on:
//
//   - Apple Terminal and the Linux console ignore it, so those cells kept the
//     profile's background — light, blue, whatever it was — between panels
//     drawn in the theme's dark surfaces.
//   - Where it works it replaces the user's background outright, including a
//     transparent or image background, for as long as the program runs — and
//     for good if the terminal does not implement the reset (OSC 110/111),
//     the multiplexer drops it, or the process is killed before sending it.
//   - Inside tmux it recolors the pane, not the terminal, with the same
//     reset caveat.
//
// So the frame carries its own colors instead, and the terminal's defaults
// are left alone. Three things are rewritten in one pass:
//
//   - a reset (SGR 0) is followed by the base colors, and "default
//     foreground/background" (39/49) become the base colors;
//   - every line starts in the base colors, is padded with them to the full
//     width, and ends with a reset;
//   - the frame is padded to the full height.
//
// Width is counted in the same pass rather than measured per line: grapheme
// segmentation over a styled frame is the most expensive thing in the
// profile (§16), and a frame is mostly ASCII and box drawing.
//
// A theme whose background is lipgloss.NoColor is deliberately transparent
// and is returned untouched.
func (a *App) paintFrame(frame string) string {
	bg, ok := sgrColor(a.theme.Background, 48)
	if !ok {
		return frame
	}
	fg, ok := sgrColor(a.theme.Text, 38)
	if !ok {
		return frame
	}
	base := "\x1b[" + fg + ";" + bg + "m"

	var out strings.Builder
	out.Grow(len(frame) + len(frame)/8 + a.height*(len(base)+8))
	rows := 0
	for len(frame) > 0 || rows == 0 {
		line := frame
		if i := strings.IndexByte(frame, '\n'); i >= 0 {
			line, frame = frame[:i], frame[i+1:]
		} else {
			frame = ""
		}
		if rows > 0 {
			out.WriteByte('\n')
		}
		rows++
		out.WriteString(base)
		cells := paintLine(&out, line, fg, bg, base)
		if pad := a.width - cells; pad > 0 {
			// The line may have ended inside a styled span; the padding
			// belongs to the surface, not to that span.
			out.WriteString("\x1b[m")
			out.WriteString(base)
			out.WriteString(strings.Repeat(" ", pad))
		}
		out.WriteString("\x1b[m")
	}
	if a.width > 0 {
		blank := base + strings.Repeat(" ", a.width) + "\x1b[m"
		for ; rows < a.height; rows++ {
			out.WriteByte('\n')
			out.WriteString(blank)
		}
	}
	return out.String()
}

// paintLine copies one line, rewriting its SGR sequences against the base
// colors, and returns the number of cells it occupies.
func paintLine(out *strings.Builder, line, fg, bg, base string) int {
	cells := 0
	for len(line) > 0 {
		esc := strings.IndexByte(line, '\x1b')
		text := line
		if esc >= 0 {
			text = line[:esc]
		}
		out.WriteString(text)
		cells += cellWidth(text)
		if esc < 0 {
			break
		}
		line = line[esc:]
		switch {
		case strings.HasPrefix(line, "\x1b["):
			end := 2
			for end < len(line) && (line[end] < 0x40 || line[end] > 0x7e) {
				end++
			}
			if end >= len(line) {
				out.WriteString(line)
				return cells
			}
			if line[end] == 'm' {
				out.WriteString(paintSGR(line[2:end], fg, bg, base))
			} else {
				out.WriteString(line[:end+1])
			}
			line = line[end+1:]
		case strings.HasPrefix(line, "\x1b]"):
			// An OSC (a hyperlink): through to its terminator, no cells.
			end := len(line)
			if i := strings.Index(line, "\x1b\\"); i >= 0 {
				end = i + 2
			}
			if i := strings.IndexByte(line, '\a'); i >= 0 && i+1 < end {
				end = i + 1
			}
			out.WriteString(line[:end])
			line = line[end:]
		default:
			out.WriteByte('\x1b')
			line = line[1:]
		}
	}
	return cells
}

// paintSGR rewrites one SGR parameter list: a reset is followed by the base
// colors, and the "default color" parameters name the base colors.
func paintSGR(params, fg, bg, base string) string {
	if params == "" || params == "0" {
		return "\x1b[m" + base
	}
	if !strings.Contains(params, "9") && !strings.Contains(params, "0") {
		// Nothing here can be a reset or a default-color parameter.
		return "\x1b[" + params + "m"
	}
	fields := strings.Split(params, ";")
	out := make([]string, 0, len(fields)+8)
	for i := 0; i < len(fields); i++ {
		switch fields[i] {
		case "", "0":
			out = append(out, "0", fg, bg)
		case "39":
			out = append(out, fg)
		case "49":
			out = append(out, bg)
		case "38", "48", "58":
			// An extended color: its arguments are not parameters of their
			// own (a "0" or "49" among them is a channel value).
			take := 1
			if i+1 < len(fields) {
				switch fields[i+1] {
				case "2":
					take = 5
				case "5":
					take = 3
				}
			}
			take = min(take, len(fields)-i)
			out = append(out, fields[i:i+take]...)
			i += take - 1
		default:
			out = append(out, fields[i])
		}
	}
	return "\x1b[" + strings.Join(out, ";") + "m"
}

// cellWidth counts the cells plain text occupies. ASCII and the box-drawing
// and symbol ranges the interface is built from are one cell each; anything
// that could be wide or zero-width is looked up.
func cellWidth(text string) int {
	cells := 0
	for i := 0; i < len(text); {
		if text[i] < utf8.RuneSelf {
			cells++
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size
		switch {
		case r >= 0x2500 && r <= 0x25ff, r >= 0xa0 && r < 0x300:
			// Box drawing, block elements, geometric shapes; Latin-1 and
			// Latin Extended letters.
			cells++
		default:
			cells += ansi.WcWidth.StringWidth(string(r))
		}
	}
	return cells
}

// sgrColor renders a color as SGR truecolor parameters ("38;2;r;g;b" for
// kind 38). False for a color that is deliberately absent.
func sgrColor(c color.Color, kind int) (string, bool) {
	if c == nil {
		return "", false
	}
	if _, none := c.(lipgloss.NoColor); none {
		return "", false
	}
	r, g, b, alpha := c.RGBA()
	if alpha == 0 {
		return "", false
	}
	return strconv.Itoa(kind) + ";2;" + strconv.Itoa(int(r>>8)) + ";" + strconv.Itoa(int(g>>8)) + ";" + strconv.Itoa(int(b>>8)), true
}
