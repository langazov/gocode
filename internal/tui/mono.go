package tui

import (
	"image/color"
	"os"
	"strconv"
	"strings"
)

// monochromeRequested reports whether the environment asked for no color
// (https://no-color.org: NO_COLOR set to anything but the empty string).
func monochromeRequested() bool {
	return os.Getenv("NO_COLOR") != ""
}

// monoFrame rewrites a finished frame for a terminal that asked for no color.
//
// The renderer already drops color there, but color is how this interface
// says two things nothing else on the row repeats: which row is selected (an
// accent background) and which text is secondary (the muted foreground).
// Stripped, a dialog's selection was down to a bold title and a placeholder
// read as typed text. So before the colors go, the two meanings are moved to
// attributes that survive: an accent background becomes reverse video, muted
// text becomes faint. Every other color is removed here rather than left to
// the renderer, so the result does not depend on the profile it detects.
//
// It works on the frame, not at the style sites, because there are over a
// hundred of those across the app and the dialog package and a selection
// missed at any one of them is invisible in exactly the mode nobody tests.
func (a *App) monoFrame(frame string) string {
	accents := []color.Color{
		a.theme.Primary, a.theme.Secondary, a.theme.Accent,
		a.theme.Warning, a.theme.Error, a.theme.Success,
	}
	isAccent := func(r, g, b int) bool {
		for _, c := range accents {
			if sameRGB(c, r, g, b) {
				return true
			}
		}
		return false
	}

	state := monoState{isAccent: isAccent, muted: a.theme.TextMuted}
	var out strings.Builder
	out.Grow(len(frame))
	for {
		start := strings.Index(frame, "\x1b[")
		if start < 0 {
			out.WriteString(frame)
			break
		}
		out.WriteString(frame[:start])
		rest := frame[start+2:]
		end := 0
		for end < len(rest) && (rest[end] == ';' || (rest[end] >= '0' && rest[end] <= '9')) {
			end++
		}
		if end >= len(rest) || rest[end] != 'm' {
			// Not an SGR sequence (cursor movement, a truncated tail):
			// passed through untouched.
			out.WriteString("\x1b[")
			frame = rest
			continue
		}
		out.WriteString(state.rewrite(rest[:end]))
		frame = rest[end+1:]
	}
	return out.String()
}

// monoState is the running style monoFrame tracks across a frame. It has to
// be running: the compositor emits style *changes* ("background is now the
// panel's") rather than a reset before every span, so whether reverse or
// faint must be switched off depends on what an earlier sequence turned on.
type monoState struct {
	isAccent func(r, g, b int) bool
	muted    color.Color

	accentBg, mutedFg bool // what the colors last set would have shown
	reverse, faint    bool // what has been emitted for them
	bold              bool
}

// rewrite turns one SGR parameter list into its colorless equivalent: colors
// out, reverse on while the background is an accent, faint on while the
// foreground is the muted color (and not reversed — the selected row's own
// secondary text must stay legible). A sequence that only changed colors to
// no visible effect disappears.
func (s *monoState) rewrite(params string) string {
	if params == "" {
		params = "0"
	}
	fields := strings.Split(params, ";")
	nums := make([]int, len(fields))
	for i, f := range fields {
		nums[i], _ = strconv.Atoi(f)
	}
	var keep []string
	for i := 0; i < len(nums); i++ {
		n := nums[i]
		switch {
		case n == 0:
			*s = monoState{isAccent: s.isAccent, muted: s.muted}
			keep = []string{"0"}
		case n == 1:
			s.bold = true
			keep = append(keep, "1")
		case n == 22:
			s.bold, s.faint = false, false
			keep = append(keep, "22")
		case n == 38 || n == 48:
			switch {
			case i+4 < len(nums) && nums[i+1] == 2:
				r, g, b := nums[i+2], nums[i+3], nums[i+4]
				if n == 48 {
					s.accentBg = s.isAccent(r, g, b)
				} else {
					s.mutedFg = sameRGB(s.muted, r, g, b)
				}
				i += 4
			case i+2 < len(nums) && nums[i+1] == 5:
				if n == 48 {
					s.accentBg = false
				} else {
					s.mutedFg = false
				}
				i += 2
			}
		case n == 39 || (n >= 30 && n <= 37) || (n >= 90 && n <= 97):
			s.mutedFg = false
		case n == 49 || (n >= 40 && n <= 47) || (n >= 100 && n <= 107):
			s.accentBg = false
		default:
			keep = append(keep, fields[i])
		}
	}
	if s.accentBg != s.reverse {
		s.reverse = s.accentBg
		if s.reverse {
			keep = append(keep, "7")
		} else {
			keep = append(keep, "27")
		}
	}
	if faint := s.mutedFg && !s.accentBg; faint != s.faint {
		s.faint = faint
		if faint {
			keep = append(keep, "2")
		} else {
			// 22 clears bold along with faint; put bold back if it was on.
			keep = append(keep, "22")
			if s.bold {
				keep = append(keep, "1")
			}
		}
	}
	if len(keep) == 0 {
		return ""
	}
	if len(keep) == 1 && keep[0] == "0" {
		return "\x1b[m"
	}
	return "\x1b[" + strings.Join(keep, ";") + "m"
}

// sameRGB compares a theme color with 8-bit channels read back from a frame.
func sameRGB(c color.Color, r, g, b int) bool {
	if c == nil {
		return false
	}
	cr, cg, cb, ca := c.RGBA()
	if ca == 0 {
		return false
	}
	return int(cr>>8) == r && int(cg>>8) == g && int(cb>>8) == b
}

// blankBackdrop is what a dialog is composited over when there is no color to
// dim the view behind it with: an empty screen. A dialog's edge is its panel
// background, so without color the chat's text ran straight into the
// dialog's on every row they shared.
func (a *App) blankBackdrop() string {
	line := strings.Repeat(" ", a.width)
	lines := make([]string, a.height)
	for i := range lines {
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}
