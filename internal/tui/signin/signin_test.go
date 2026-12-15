package signin

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/langazov/gocode-go/internal/tui/theme"
)

type recorder struct {
	calls  int
	creds  Credentials
	result Result
	err    error
	// opened collects the URLs handed to the browser; openErr fails them.
	opened  []string
	openErr error
}

func (r *recorder) submit(_ context.Context, c Credentials) (Result, error) {
	r.calls++
	r.creds = c
	return r.result, r.err
}

func (r *recorder) open(url string) error {
	r.opened = append(r.opened, url)
	return r.openErr
}

func newTestModel(opts Options, rec *recorder) *model {
	opts.Theme = theme.Dark()
	opts.Submit = rec.submit
	opts.SignupURL = "https://gocoder.org/#/register"
	opts.OpenBrowser = rec.open
	return newModel(context.Background(), opts)
}

func keyMsg(k string) tea.KeyPressMsg {
	switch k {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "shift+tab":
		return tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	}
	r := []rune(k)[0]
	return tea.KeyPressMsg{Code: r, Text: k}
}

// press sends keys, discarding commands (cursor blinks sleep).
func press(m *model, keys ...string) tea.Cmd {
	var last tea.Cmd
	for _, k := range keys {
		_, last = m.Update(keyMsg(k))
	}
	return last
}

func typeText(m *model, text string) {
	for _, r := range text {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// settle runs a submit command — a batch of the spinner's first tick and
// the Submit call, neither of which sleeps — and feeds the result back.
func settle(t *testing.T, m *model, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a submit command")
	}
	var run func(tea.Cmd)
	run = func(c tea.Cmd) {
		switch msg := c().(type) {
		case tea.BatchMsg:
			for _, sub := range msg {
				if sub != nil {
					run(sub)
				}
			}
		case submitDoneMsg, signupOpenedMsg:
			m.Update(msg)
		}
	}
	run(cmd)
}

func TestCreateAccountOpensTheSignupPageThenLogsIn(t *testing.T) {
	rec := &recorder{result: Result{Name: "alice", Email: "alice@example.com", KeyPrefix: "gk_ab12", Path: "/tmp/gocoder.json"}}
	m := newTestModel(Options{AllowSkip: true}, rec)

	settle(t, m, press(m, "enter")) // "Create an account" is first
	if m.screen != ScreenRegister || len(rec.opened) != 1 || rec.opened[0] != "https://gocoder.org/#/register" {
		t.Fatalf("screen = %v, opened = %v", m.screen, rec.opened)
	}
	if out := m.render(); !strings.Contains(out, "open in your browser") || !strings.Contains(out, "https://gocoder.org/#/register") {
		t.Fatalf("render:\n%s", out)
	}
	settle(t, m, press(m, "o")) // open it again
	if len(rec.opened) != 2 {
		t.Fatalf("opened = %v", rec.opened)
	}

	press(m, "enter") // back from the browser: log in
	if m.screen != ScreenLogin {
		t.Fatalf("screen = %v, want login", m.screen)
	}
	typeText(m, "alice@example.com")
	press(m, "tab")
	typeText(m, "correct-horse")
	settle(t, m, press(m, "enter"))

	if rec.calls != 1 || rec.creds != (Credentials{Email: "alice@example.com", Password: "correct-horse"}) {
		t.Fatalf("submit calls=%d creds=%+v", rec.calls, rec.creds)
	}
	if m.screen != screenDone || !strings.Contains(m.render(), "Welcome, alice.") {
		t.Fatalf("screen = %v, render:\n%s", m.screen, m.render())
	}
	press(m, "enter")
	if !m.quitting || m.outcome.Status != StatusSignedIn || m.outcome.Result.KeyPrefix != "gk_ab12" {
		t.Fatalf("outcome = %+v", m.outcome)
	}
	if !strings.Contains(m.doneLine(), "Signed in to gocoder.org as alice <alice@example.com>") {
		t.Fatalf("done line = %q", m.doneLine())
	}
}

func TestSignupPageThatCannotBeOpenedShowsItsAddress(t *testing.T) {
	rec := &recorder{openErr: errors.New("no display")}
	m := newTestModel(Options{Start: ScreenRegister}, rec)
	settle(t, m, m.Init())

	if len(rec.opened) != 1 {
		t.Fatalf("opened = %v", rec.opened)
	}
	if out := m.render(); !strings.Contains(out, "Couldn't open a browser") || !strings.Contains(out, "https://gocoder.org/#/register") {
		t.Fatalf("render:\n%s", out)
	}
	if rec.calls != 0 {
		t.Fatal("nothing may be submitted from the signup step")
	}
	press(m, "esc") // started here: nowhere to go back to
	if !m.quitting || m.outcome.Status != StatusCancelled {
		t.Fatalf("outcome = %+v", m.outcome)
	}
}

func TestSignupStepGoesBackToTheMenu(t *testing.T) {
	m := newTestModel(Options{AllowSkip: true}, &recorder{})
	press(m, "enter", "esc")
	if m.screen != ScreenMenu || m.quitting {
		t.Fatalf("screen = %v quitting = %v", m.screen, m.quitting)
	}
}

func TestInvalidEmailFocusesEmail(t *testing.T) {
	m := newTestModel(Options{Start: ScreenLogin}, &recorder{})
	typeText(m, "not-an-email")
	press(m, "tab")
	typeText(m, "whatever1")
	press(m, "enter")
	if m.errField != 0 || m.focus != 0 {
		t.Fatalf("errField=%d focus=%d", m.errField, m.focus)
	}
}

func TestSubmitErrorIsShownAndReported(t *testing.T) {
	rec := &recorder{err: errors.New("invalid email or password")}
	m := newTestModel(Options{AllowSkip: true}, rec)

	press(m, "down", "enter") // "Log in"
	typeText(m, "alice@example.com")
	press(m, "tab")
	typeText(m, "wrong-password")
	settle(t, m, press(m, "enter"))

	if m.screen != ScreenLogin || m.busy || !strings.Contains(m.render(), "invalid email or password") {
		t.Fatalf("screen=%v busy=%v render:\n%s", m.screen, m.busy, m.render())
	}
	press(m, "esc") // back to the menu, email remembered
	if m.screen != ScreenMenu || m.email != "alice@example.com" {
		t.Fatalf("screen=%v email=%q", m.screen, m.email)
	}
	press(m, "esc") // skip
	if m.outcome.Status != StatusSkipped || m.outcome.LastErr == nil {
		t.Fatalf("outcome = %+v", m.outcome)
	}
}

func TestDirectFormEscCancels(t *testing.T) {
	m := newTestModel(Options{Start: ScreenLogin}, &recorder{})
	press(m, "esc")
	if !m.quitting || m.outcome.Status != StatusCancelled {
		t.Fatalf("outcome = %+v", m.outcome)
	}
}

func TestCtrlCCancelsAnywhere(t *testing.T) {
	m := newTestModel(Options{AllowSkip: true}, &recorder{})
	press(m, "enter")
	typeText(m, "a")
	press(m, "ctrl+c")
	if m.outcome.Status != StatusCancelled {
		t.Fatalf("outcome = %+v", m.outcome)
	}
}

func TestPasswordsNeverRenderInPlainText(t *testing.T) {
	m := newTestModel(Options{Start: ScreenLogin}, &recorder{})
	typeText(m, "alice@example.com")
	press(m, "tab")
	typeText(m, "hunter2secret")
	if out := m.render(); strings.Contains(out, "hunter2secret") || !strings.Contains(out, "•••") {
		t.Fatalf("password leaked or not masked:\n%s", out)
	}
}

func TestMenuWithoutSkip(t *testing.T) {
	m := newTestModel(Options{}, &recorder{})
	if len(m.menuItems()) != 2 || strings.Contains(m.render(), "Skip for now") {
		t.Fatalf("skip offered when not allowed:\n%s", m.render())
	}
	press(m, "esc")
	if m.outcome.Status != StatusCancelled {
		t.Fatalf("outcome = %+v", m.outcome)
	}
}
