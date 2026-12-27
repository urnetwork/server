//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The file screens of the console: a card as plain text with one question, and the built-in editor, which paints whole
// frames whose rows carry no positions. OPEN-7, OPEN-10 and OPEN-11 read them as the person does.
package sidecare2e

import (
	"context"
	"strings"
	"testing"
)

const (
	open6LeftKey  = "\x1b[D"
	open6Up       = "\x1b[A"
	open6Newline  = "\x1b\r"
	open6Clear    = "\x03"
	open6Export   = "\x05"
	open6Find     = "\x06"
	open6Save     = "\x13"
	open6Redo     = "\x19"
	open6Undo     = "\x1a"
	open6Hint     = "Ctrl-S save · Ctrl-F find · Ctrl-E export · Esc prompt, keeps your changes"
	open6Ask      = "[Enter to open, Esc to the prompt]"
	open6Unsaved  = "· unsaved"
	open6Conflict = "↑ ↓ choose · Enter select · Esc prompt, keeps your draft"

	// What the console sends as it gives the terminal to a card, a question or an editor.
	open6LeftScreen = "\x1b[?1049l"
)

// Waits until what the window painted since its last clearing is what holds asks for.
func (self *userPar12Console) awaitPainted(ctx context.Context, t testing.TB, what string, holds func(frame string) bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userPar12ScreenWait)
	defer cancel()
	for {
		self.stateLock.Lock()
		frame, changed := self.frame, self.changed
		self.stateLock.Unlock()
		if holds(frame) {
			open6Showed(open6Laptop, open6TerminalShown, frame)
			return frame
		}
		select {
		case <-changed:
		case <-self.drained:
			t.Fatalf("%s's window closed before it showed %s:\n%q", self.agent, what, self.painted())
		case <-ctx.Done():
			t.Fatalf("%s's window never showed %s: %v\n%q", self.agent, what, ctx.Err(), frame)
		}
	}
}

// Whether frame holds every text.
func open6Holds(texts ...string) func(string) bool {
	return func(frame string) bool {
		for _, text := range texts {
			if !strings.Contains(frame, text) {
				return false
			}
		}
		return true
	}
}

// Waits for the console's prompt with draft on it.
func (self *userPar12Console) awaitPrompt(ctx context.Context, t testing.TB, draft string) *userPar12Screen {
	t.Helper()
	return parseUserPar12Screen(self.awaitPainted(ctx, t, "the prompt with "+draft, func(frame string) bool {
		screen := parseUserPar12Screen(frame)
		// a card and its question stand below the screen the console left, whose old prompt is not back yet
		return !strings.Contains(frame, open6LeftScreen) && screen.painted() && screen.prompt() == "> "+draft && screen.holds("[Session]")
	}))
}

// Waits for the prompt to come back empty with line above it, which says how the edit ended.
func (self *userPar12Console) awaitSaid(ctx context.Context, t testing.TB, line string) {
	t.Helper()
	self.await(ctx, t, line, func(screen *userPar12Screen) bool { return screen.prompt() == "> " && screen.holds(line) })
	open6Showed(open6Laptop, open6TerminalShown, line)
}

// Enters /open at an empty prompt and waits for the file's card, which it answers.
func (self *userPar12Console) card(ctx context.Context, t testing.TB, words string, shows ...string) string {
	t.Helper()
	self.awaitPrompt(ctx, t, "")
	self.press(t, "/open "+words+userPar12Enter)
	return self.awaitPainted(ctx, t, "the card of "+words, open6Holds(append(shows, open6Ask)...))
}

// Opens the file from its card in the built-in editor and waits for its text.
func (self *userPar12Console) editor(ctx context.Context, t testing.TB, words string, shows ...string) string {
	t.Helper()
	self.card(ctx, t, words)
	self.press(t, userPar12Enter)
	return self.awaitPainted(ctx, t, "the editor on "+words, open6Holds(append(shows, open6Hint)...))
}

// The editor's rows for lines, the first at number from, as it numbers them in a file of fewer than ten lines.
func open6Rows(from int, lines ...string) string {
	rows := []string{}
	for i, line := range lines {
		rows = append(rows, string(rune('0'+from+i))+" "+strings.ReplaceAll(line, "\t", "→"))
	}
	return strings.Join(rows, "\r\n")
}
