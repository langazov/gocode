package tui

import (
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/langazov/gocode-go/internal/tui/client"
)

// The question prompt: what the question tool (and plan_enter / plan_exit,
// which go through it) parks a turn on. See TUI_RECOMENDATIONS §8.4.
//
// It is a vertical list, not the permission banner's row of buttons. A
// permission has three fixed two-word answers; a question has as many
// options as the model wrote, each with a description that is the whole
// reason to pick it. In a button row only the highlighted option's
// description was visible, so comparing two options meant arrowing back and
// forth, and four ordinary labels already overflowed an 80-column terminal.

// customAnswerLabel is the last row of every question: the free-text answer
// the question tool's description promises the model ("A 'Type your own
// answer' option is added automatically").
const customAnswerLabel = "Type your own answer"

// questionDraft is the in-progress answer to one prompt of a request.
type questionDraft struct {
	// choice is the highlighted row; len(options) is the custom-answer row.
	choice int
	// picked is the ticked rows of a multi-select (the custom row included).
	picked map[int]bool
	// custom is the typed answer, kept while the user moves around.
	custom string
	// answer is the settled answer; answered says there is one.
	answer   []string
	answered bool
}

// currentQuestion is the prompt being answered, or nil when none is pending.
func (a *App) currentQuestion() *client.QuestionPrompt {
	if a.question == nil || a.questionIndex >= len(a.question.Questions) {
		return nil
	}
	return &a.question.Questions[a.questionIndex]
}

// questionDraftFor returns the current prompt's draft, sizing the draft list
// to the request first (a refetch may swap the request pointer; the drafts
// follow the request's ID, see applyQuestions).
func (a *App) questionDraftFor() *questionDraft {
	if a.question == nil {
		return nil
	}
	for len(a.questionDrafts) < len(a.question.Questions) {
		a.questionDrafts = append(a.questionDrafts, questionDraft{})
	}
	if a.questionIndex >= len(a.questionDrafts) {
		return nil
	}
	return &a.questionDrafts[a.questionIndex]
}

func (a *App) clearQuestion() {
	a.question = nil
	a.questionIndex = 0
	a.questionDrafts = nil
	a.questionTyping = false
}

// draftAnswer is what confirming the prompt now would answer: the ticked
// rows of a multi-select, the highlighted row otherwise. The custom row
// contributes its typed text, and nothing while that is empty.
func draftAnswer(prompt *client.QuestionPrompt, draft *questionDraft) []string {
	custom := len(prompt.Options)
	label := func(row int) string {
		if row == custom {
			return strings.TrimSpace(draft.custom)
		}
		if row < custom {
			return prompt.Options[row].Label
		}
		return ""
	}
	if !prompt.Multiple {
		if text := label(draft.choice); text != "" {
			return []string{text}
		}
		return nil
	}
	var out []string
	for row := 0; row <= custom; row++ {
		if draft.picked[row] {
			if text := label(row); text != "" {
				out = append(out, text)
			}
		}
	}
	return out
}

// handleQuestionKey drives the question prompt.
//
//	up/down, k/j   move between options (left/right too, on a lone question)
//	left/right     previous / next question of a multi-question request
//	1-9            pick that option: confirms a single-select, ticks a multi
//	space          tick the highlighted option (multi-select)
//	enter          confirm; on the custom row, type the answer first
//	esc            leave the text input, otherwise dismiss the whole request
//
// Dismissing is not a cosmetic escape hatch — the tool that asked is parked
// on a channel, so escape is the user's only way to release a turn they do
// not want to answer.
func (a *App) handleQuestionKey(msg tea.KeyMsg) tea.Cmd {
	prompt, draft := a.currentQuestion(), a.questionDraftFor()
	if prompt == nil || draft == nil {
		return nil
	}
	if a.questionTyping {
		return a.handleQuestionTyping(msg, prompt, draft)
	}
	rows := len(prompt.Options) + 1
	custom := rows - 1
	many := len(a.question.Questions) > 1
	key := msg.String()
	switch key {
	case "left", "h", "right", "l":
		forward := key == "right" || key == "l"
		if many {
			a.stepQuestion(forward)
			return nil
		}
		// A lone question has no tabs to move between, so the horizontal
		// keys keep doing what they did when the options were a button row.
		if forward {
			draft.choice = (draft.choice + 1) % rows
		} else {
			draft.choice = (draft.choice + rows - 1) % rows
		}
		return nil
	case "up", "k", "shift+tab":
		draft.choice = (draft.choice + rows - 1) % rows
		return nil
	case "down", "j", "tab":
		draft.choice = (draft.choice + 1) % rows
		return nil
	case " ", "space":
		if !prompt.Multiple {
			return nil
		}
		if draft.choice == custom && strings.TrimSpace(draft.custom) == "" {
			a.questionTyping = true
			return nil
		}
		a.toggleQuestionRow(draft, draft.choice)
		return nil
	case "esc", "escape":
		request := a.question
		a.clearQuestion()
		c, requestID := a.client, request.ID
		return func() tea.Msg {
			if err := c.RejectQuestion(a.ctx, requestID); err != nil {
				return statusMsg{text: "reject failed: " + err.Error()}
			}
			return nil
		}
	case "enter":
		if draft.choice == custom && strings.TrimSpace(draft.custom) == "" {
			a.questionTyping = true
			return nil
		}
		return a.confirmQuestion(prompt, draft)
	}
	if n, err := strconv.Atoi(key); err == nil && n >= 1 && n <= rows {
		draft.choice = n - 1
		switch {
		case draft.choice == custom && strings.TrimSpace(draft.custom) == "":
			a.questionTyping = true
		case prompt.Multiple:
			a.toggleQuestionRow(draft, draft.choice)
		default:
			return a.confirmQuestion(prompt, draft)
		}
	}
	return nil
}

func (a *App) toggleQuestionRow(draft *questionDraft, row int) {
	if draft.picked == nil {
		draft.picked = map[int]bool{}
	}
	draft.picked[row] = !draft.picked[row]
}

// handleQuestionTyping owns the keyboard while the custom answer is edited.
func (a *App) handleQuestionTyping(msg tea.KeyMsg, prompt *client.QuestionPrompt, draft *questionDraft) tea.Cmd {
	custom := len(prompt.Options)
	switch msg.String() {
	case "esc", "escape":
		// Back to the list; the text is kept, so a slip is not a retype.
		a.questionTyping = false
		return nil
	case "enter":
		a.questionTyping = false
		text := strings.TrimSpace(draft.custom)
		if prompt.Multiple {
			// Typed text is one more ticked row; the list stays open for
			// the others, and an emptied input unticks it.
			if draft.picked == nil {
				draft.picked = map[int]bool{}
			}
			draft.picked[custom] = text != ""
			return nil
		}
		if text == "" {
			return nil
		}
		return a.confirmQuestion(prompt, draft)
	case "backspace":
		if runes := []rune(draft.custom); len(runes) > 0 {
			draft.custom = string(runes[:len(runes)-1])
		}
		return nil
	case "ctrl+u":
		draft.custom = ""
		return nil
	}
	if text := msg.Key().Text; text != "" {
		draft.custom += text
	}
	return nil
}

// pasteIntoQuestion puts a paste in the custom answer. Reports whether the
// question prompt took it.
func (a *App) pasteIntoQuestion(content string) bool {
	if a.question == nil || !a.questionTyping {
		return false
	}
	if draft := a.questionDraftFor(); draft != nil {
		// One line: the input is a single row, and a newline in a
		// composited row tears it.
		draft.custom += strings.Join(strings.Fields(content), " ")
	}
	return true
}

// stepQuestion moves to the neighbouring prompt of a multi-question request.
func (a *App) stepQuestion(forward bool) {
	total := len(a.question.Questions)
	if forward {
		a.questionIndex = (a.questionIndex + 1) % total
	} else {
		a.questionIndex = (a.questionIndex + total - 1) % total
	}
}

// confirmQuestion settles the current prompt, then moves to the next one
// still unanswered, or replies once every prompt has an answer.
func (a *App) confirmQuestion(prompt *client.QuestionPrompt, draft *questionDraft) tea.Cmd {
	answer := draftAnswer(prompt, draft)
	if len(answer) == 0 {
		// A multi-select with nothing ticked would send an empty answer the
		// tool cannot act on; treat enter as choosing the highlighted row.
		if draft.choice >= len(prompt.Options) {
			return nil
		}
		answer = []string{prompt.Options[draft.choice].Label}
	}
	draft.answer, draft.answered = answer, true

	total := len(a.question.Questions)
	for step := 1; step < total; step++ {
		next := (a.questionIndex + step) % total
		if next >= len(a.questionDrafts) || !a.questionDrafts[next].answered {
			a.questionIndex = next
			return nil
		}
	}
	answers := make([][]string, total)
	for i := range answers {
		answers[i] = a.questionDrafts[i].answer
	}
	request := a.question
	a.clearQuestion()
	c, requestID := a.client, request.ID
	return func() tea.Msg {
		if err := c.ReplyQuestion(a.ctx, requestID, answers); err != nil {
			return statusMsg{text: "reply failed: " + err.Error()}
		}
		return nil
	}
}

// questionBanner renders the pending question. It shares the permission
// banner's slot and chrome — both are a blocked turn asking the user
// something — but is keyed on Primary rather than Warning: a question is a
// choice, not a risk.
//
// Returns "" when nothing is pending, which is what keeps it out of the
// layout's height budget.
func (a *App) questionBanner() string {
	prompt, draft := a.currentQuestion(), a.questionDraftFor()
	if prompt == nil || draft == nil {
		return ""
	}
	width := max(a.contentWidth()-6, 10)
	st := a.styles()
	primary := lipgloss.NewStyle().Foreground(a.theme.Primary)

	lines := []string{a.questionHeader(prompt, width), ""}
	// The question is the content, so it is Text; muted is for the
	// annotations under each option.
	//
	// On a short terminal it gives way before the options do: it keeps at
	// least one line, and the options at least the three rows a windowed
	// list needs (↑ more, the row under the cursor, ↓ more).
	question := wrapWords(prompt.Question, width)
	if room := max(a.questionBudget()-3-3, 1); len(question) > room {
		question = question[:room]
		question[room-1] = truncateRunes(question[room-1], width-1) + "…"
	}
	for _, line := range question {
		lines = append(lines, st.Text.Render(line))
	}
	lines = append(lines, "")
	fixed := len(lines)

	rows := len(prompt.Options) + 1
	custom := rows - 1
	// Marker column: "❯ " cursor, then "1. " or, on a multi-select, "● ".
	numberWidth := len(strconv.Itoa(rows)) + 2
	indent := 2 + numberWidth
	if prompt.Multiple {
		indent += 2
	}
	textWidth := max(width-indent, 8)

	type optionBlock struct{ lines []string }
	blocks := make([]optionBlock, rows)
	for row := 0; row < rows; row++ {
		focused := row == draft.choice
		cursor := "  "
		if focused {
			cursor = primary.Render("❯ ")
		}
		number := fmt.Sprintf("%*d. ", numberWidth-2, row+1)
		mark := ""
		if prompt.Multiple {
			// The ticked set has to be visible on rows the cursor is not
			// on; the highlight alone cannot show both.
			mark = "○ "
			if draft.picked[row] {
				mark = "● "
			}
		}
		label, description := "", ""
		switch {
		case row < custom:
			label, description = prompt.Options[row].Label, prompt.Options[row].Description
		case a.questionTyping && focused:
			label = draft.custom + "▌"
		case strings.TrimSpace(draft.custom) != "":
			label, description = draft.custom, "Your answer · enter to send, type to change"
			if prompt.Multiple {
				description = "Your answer · space to include or leave out"
			}
		default:
			label = customAnswerLabel
		}
		labelStyle := st.Text
		switch {
		case focused:
			labelStyle = primary.Bold(true)
		case row == custom && strings.TrimSpace(draft.custom) == "":
			labelStyle = st.Muted
		}
		head := cursor + st.Muted.Render(number)
		if mark != "" {
			markStyle := st.Muted
			if draft.picked[row] {
				markStyle = primary
			}
			head += markStyle.Render(mark)
		}
		block := optionBlock{lines: []string{head + labelStyle.Render(truncateRunes(label, textWidth))}}
		if description != "" {
			pad := strings.Repeat(" ", indent)
			if focused {
				// The option under the cursor reads in full; the others
				// get one line, enough to compare by.
				for _, line := range wrapWords(description, textWidth) {
					block.lines = append(block.lines, pad+st.Muted.Render(line))
				}
			} else {
				block.lines = append(block.lines, pad+st.Muted.Render(truncateRunes(description, textWidth)))
			}
		}
		blocks[row] = block
	}

	// Fit the option list into the banner's row budget, giving up the least
	// useful rows first: the other options' descriptions, then all but one
	// line of the focused one, then whole options away from the cursor, and
	// last the focused description. The header, the question's first line
	// and the hint bar are never what gives way.
	budget := max(a.questionBudget()-fixed, 1)
	first, last := 0, rows-1
	need := func() int {
		n := 0
		for _, b := range blocks {
			n += len(b.lines)
		}
		if first > 0 {
			n++ // the "↑ N more" row
		}
		if last < rows-1 {
			n++
		}
		return n
	}
	if need() > budget {
		for row := range blocks {
			if row != draft.choice {
				blocks[row].lines = blocks[row].lines[:1]
			}
		}
	}
	if need() > budget && len(blocks[draft.choice].lines) > 2 {
		blocks[draft.choice].lines = blocks[draft.choice].lines[:2]
	}
	for need() > budget && last > first {
		// Trim from whichever end is farther from the cursor.
		if draft.choice-first > last-draft.choice {
			blocks[first].lines = nil
			first++
		} else {
			blocks[last].lines = nil
			last--
		}
	}
	if need() > budget {
		blocks[draft.choice].lines = blocks[draft.choice].lines[:1]
	}
	if first > 0 {
		lines = append(lines, st.Muted.Render(fmt.Sprintf("  ↑ %d more", first)))
	}
	for row := first; row <= last; row++ {
		lines = append(lines, blocks[row].lines...)
	}
	if last < rows-1 {
		lines = append(lines, st.Muted.Render(fmt.Sprintf("  ↓ %d more", rows-1-last)))
	}

	barStyle := lipgloss.NewStyle().
		Background(a.theme.BackgroundElement).
		PaddingTop(1).
		PaddingBottom(1).
		PaddingLeft(2).
		PaddingRight(3).
		Width(a.contentWidth() - 1)
	style := a.splitBorderPanelCustom(withLeftBorder(a.contentWidth()-2), a.theme.Primary, 1, 3)
	return style.Render(strings.Join(lines, "\n")) + "\n" +
		barStyle.Render(a.questionHints(prompt, draft, a.contentWidth()-1-5))
}

// questionBudget is how many rows the question's body may take. It is the
// permission banner's arithmetic with a higher cap: a question's options are
// the content, where a permission's body is a preview.
func (a *App) questionBudget() int {
	budget := questionMaxHeight
	// The hint bar (3 rows), the panel's own padding (2) and three timeline
	// rows still have to fit.
	if available := a.height - 3 - 2 - 3 - 2; available < budget {
		budget = available
	}
	return max(budget, 4)
}

// questionMaxHeight caps the question body on a tall terminal.
const questionMaxHeight = 22

// questionHeader is the "?" row. One question shows its header; several show
// every header as a strip — the current one in Primary, settled ones ticked —
// so it is visible how many there are and which are done. A strip too wide
// for the column falls back to the header and an "n of N" count.
func (a *App) questionHeader(prompt *client.QuestionPrompt, width int) string {
	st := a.styles()
	name := func(p client.QuestionPrompt, i int) string {
		if p.Header != "" {
			return p.Header
		}
		return fmt.Sprintf("Question %d", i+1)
	}
	questions := a.question.Questions
	if len(questions) == 1 {
		header := prompt.Header
		if header == "" {
			header = "Question"
		}
		return st.Text.Render("? ") + st.Text.Bold(true).Render(truncateRunes(header, width-2))
	}
	var plain, styled []string
	for i, q := range questions {
		label := name(q, i)
		if i < len(a.questionDrafts) && a.questionDrafts[i].answered {
			label = "✓ " + label
		}
		plain = append(plain, label)
		switch {
		case i == a.questionIndex:
			styled = append(styled, lipgloss.NewStyle().Foreground(a.theme.Primary).Bold(true).Underline(true).Render(label))
		default:
			styled = append(styled, st.Muted.Render(label))
		}
	}
	if lipgloss.Width(strings.Join(plain, "   "))+2 <= width {
		return st.Text.Render("? ") + strings.Join(styled, st.Muted.Render("   "))
	}
	count := fmt.Sprintf("  %d of %d", a.questionIndex+1, len(questions))
	return st.Text.Render("? ") +
		st.Text.Bold(true).Render(truncateRunes(name(*prompt, a.questionIndex), max(width-2-len(count), 4))) +
		st.Muted.Render(count)
}

// questionHints is the bar under the question: only the keys that are live
// right now, dropped from the end until the row fits.
func (a *App) questionHints(prompt *client.QuestionPrompt, draft *questionDraft, width int) string {
	var pairs [][2]string
	switch {
	case a.questionTyping:
		pairs = [][2]string{{"enter", "use answer"}, {"esc", "back to options"}}
	default:
		confirm := "confirm"
		total := len(a.question.Questions)
		answered := 0
		for i := range a.questionDrafts {
			if a.questionDrafts[i].answered && i != a.questionIndex {
				answered++
			}
		}
		if total > 1 && answered < total-1 {
			confirm = "next"
		} else if total > 1 {
			confirm = "send answers"
		}
		pairs = append(pairs, [2]string{"enter", confirm}, [2]string{"↑↓", "choose"})
		if prompt.Multiple {
			pairs = append(pairs, [2]string{"space", "tick"})
		}
		pairs = append(pairs, [2]string{fmt.Sprintf("1-%d", min(len(prompt.Options)+1, 9)), "pick"})
		if total > 1 {
			pairs = append(pairs, [2]string{"←→", "question"})
		}
		pairs = append(pairs, [2]string{"esc", "dismiss"})
	}
	for len(pairs) > 1 {
		var plain []string
		for _, p := range pairs {
			plain = append(plain, p[0]+" "+p[1])
		}
		if lipgloss.Width(strings.Join(plain, "  ")) <= width {
			break
		}
		// "esc dismiss" is the way out and stays; the one before it goes.
		pairs = append(pairs[:len(pairs)-2], pairs[len(pairs)-1])
	}
	var out []string
	for _, p := range pairs {
		out = append(out, a.hintPair(p[0], p[1]))
	}
	return strings.Join(out, "  ")
}
