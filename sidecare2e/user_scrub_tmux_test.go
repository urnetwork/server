//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCRUB-12's second terminal, where Dana keeps her consoles inside tmux (DESIGN-COMPUTE §37.11). tmux stands between a
// console and her terminal with a history and paste buffers of its own, and the case reads both from the real program.
package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

const (
	// the folder with Debian's tmux and the one library of it that the worker's image lacks, as the archive published them
	userScrubTmuxPackages = "UR_E2E_TMUX"
	// how many lines Dana has tmux keep of each window, past all that `ur harness --json` prints
	userScrubTmuxHistoryLimit = "50000"
	// how a console's pills begin, whose row it paints last
	userScrubTmuxPills = "[Session]"
)

// Reports the case as not run without tmux.
func requireUserScrubTmux(t *testing.T) {
	t.Helper()
	if os.Getenv(userScrubTmuxPackages) == "" {
		t.Skipf("not run: a console inside tmux, with the pane, the history and the paste buffers that tmux keeps, requires Debian's packages "+
			"of tmux in the folder that %s names (container/README.md). TestE2eUserScrub12 and TestE2eUserScrub12Laptop run all else of the case", userScrubTmuxPackages)
	}
}

// Dana's tmux: one server on her laptop, and a window of her terminal on each of its sessions.
type userScrubTmux struct {
	cli     *userGatewayCli
	program string
	// where the library lies that no other program loads
	libraries string
	socket    string
}

// Unpacks the packages, whose server starts with its first window and ends with its last.
func newUserScrubTmux(ctx context.Context, t testing.TB, cli *userGatewayCli) *userScrubTmux {
	t.Helper()
	packages, err := filepath.Glob(filepath.Join(os.Getenv(userScrubTmuxPackages), "*.deb"))
	if err != nil || len(packages) == 0 {
		t.Fatalf("%s names no folder with Debian packages: %v", userScrubTmuxPackages, err)
	}
	// not the test's own folder, for a socket's path holds 107 bytes
	folder, err := os.MkdirTemp("", "tmux-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(folder) })
	for _, name := range packages {
		if output, err := exec.CommandContext(ctx, "dpkg-deb", "--extract", name, folder).CombinedOutput(); err != nil {
			t.Fatalf("unpack %s: %v\n%s", filepath.Base(name), err, output)
		}
	}
	libraries, err := filepath.Glob(filepath.Join(folder, "usr/lib/*/libevent_core-*.so.*"))
	if err != nil || len(libraries) == 0 {
		t.Fatalf("the packages %v hold no libevent_core: %v", packages, err)
	}
	tmux := &userScrubTmux{cli: cli, program: filepath.Join(folder, "usr/bin/tmux"), libraries: filepath.Dir(libraries[0]), socket: filepath.Join(folder, "socket")}
	t.Logf("Dana's terminal multiplexer is %s", strings.TrimSpace(tmux.say(ctx, t, "-V")))
	t.Cleanup(func() {
		// a case that failed leaves its windows open
		tmux.command(context.WithoutCancel(ctx), "kill-server").Run()
	})
	return tmux
}

// tmux as Dana runs it on her laptop, with nothing of a configuration that the machine may hold.
func (self *userScrubTmux) command(ctx context.Context, args ...string) *exec.Cmd {
	command := self.cli.command(ctx, self.program, append([]string{"-u", "-f", "/dev/null", "-S", self.socket}, args...)...)
	command.Env = append(slices.Clone(command.Env), "LD_LIBRARY_PATH="+self.libraries)
	return command
}

// What tmux answers to one of its commands.
func (self *userScrubTmux) say(ctx context.Context, t testing.TB, args ...string) string {
	t.Helper()
	output, err := self.command(ctx, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("tmux %v: %v\n%s", args, err, output)
	}
	return string(output)
}

// One window of Dana's terminal with tmux in it, and the only pane of its session.
type userScrubTmuxPane struct {
	tmux    *userScrubTmux
	session string
	window  *userPar12Console
}

// Opens a window whose pane runs script, with ur as its $0 and the agent's name as its $1.
func (self *userScrubTmux) open(ctx context.Context, t testing.TB, session, agent, script string) *userScrubTmuxPane {
	t.Helper()
	command := self.command(ctx, "set-option", "-g", "history-limit", userScrubTmuxHistoryLimit, ";",
		"new-session", "-s", session, "/bin/sh", "-c", script, self.cli.executable, agent)
	pane := &userScrubTmuxPane{tmux: self, session: session, window: startUserPar12Console(t, command, agent)}
	// tmux's own line at the foot: the session is there to be asked about
	pane.window.redactAwaitSent(ctx, t, "["+session+"]")
	return pane
}

// What tmux holds of a pane.
type userScrubTmuxKept struct {
	screen string
	// a console is on the alternate screen
	covered bool
	// the lines that left the main screen, as tmux's history keeps them, and the main screen itself, also while a console
	// covers it
	main string
}

// Reads all that tmux holds of the pane, each line that it wrapped as the one line it was.
func (self *userScrubTmuxPane) kept(ctx context.Context, t testing.TB) *userScrubTmuxKept {
	t.Helper()
	capture := func(args ...string) string {
		return self.tmux.say(ctx, t, append([]string{"capture-pane", "-p", "-J", "-t", self.session}, args...)...)
	}
	var historyCount, alternate int
	state := self.tmux.say(ctx, t, "display-message", "-p", "-t", self.session, "#{history_size} #{alternate_on}")
	if _, err := fmt.Sscan(state, &historyCount, &alternate); err != nil {
		t.Fatalf("tmux says of the pane %s: %q", self.session, state)
	}
	kept := &userScrubTmuxKept{screen: capture(), covered: alternate == 1}
	if historyCount != 0 {
		// an empty history would answer the screen's first line
		kept.main = capture("-S", "-", "-E", "-1")
	}
	if kept.covered {
		// quietly, for the console may close meanwhile
		kept.main += capture("-a", "-q")
	} else {
		kept.main += kept.screen
	}
	return kept
}

// Waits until tmux holds of the pane what holds asks for. tmux paints each change of the pane in Dana's window, so what the
// window is sent says when to look again.
func (self *userScrubTmuxPane) await(ctx context.Context, t testing.TB, what string, holds func(kept *userScrubTmuxKept) bool) *userScrubTmuxKept {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, userPar12ScreenWait)
	defer cancel()
	for {
		self.window.stateLock.Lock()
		changed := self.window.changed
		self.window.stateLock.Unlock()
		kept := self.kept(ctx, t)
		if holds(kept) {
			return kept
		}
		select {
		case <-changed:
		case <-self.window.drained:
			t.Fatalf("tmux's window %s closed before it showed %s:\n%s", self.session, what, kept.screen)
		case <-waitCtx.Done():
			t.Fatalf("tmux's window %s never showed %s: %v\n%s", self.session, what, waitCtx.Err(), kept.screen)
		}
	}
}

// Presses a page key until the console in the pane shows text.
func (self *userScrubTmuxPane) page(ctx context.Context, t testing.TB, key, text string) {
	t.Helper()
	const pageCount = 12
	shown := self.kept(ctx, t).screen
	for range pageCount {
		if strings.Contains(shown, text) {
			return
		}
		before := shown
		self.window.press(t, key)
		shown = self.await(ctx, t, "the next page", func(kept *userScrubTmuxKept) bool {
			return kept.screen != before && strings.Contains(kept.screen, userScrubTmuxPills)
		}).screen
	}
	t.Fatalf("the console in tmux's window %s has no %q on %d pages:\n%s", self.session, text, pageCount, shown)
}

// Dana copies the last line with text in tmux's copy mode. Answers what its newest paste buffer then holds.
func (self *userScrubTmuxPane) copyLine(ctx context.Context, t testing.TB, text string) string {
	t.Helper()
	self.tmux.say(ctx, t, "copy-mode", "-t", self.session)
	for _, words := range [][]string{{"search-backward-text", text}, {"select-line"}, {"copy-selection-and-cancel"}} {
		self.tmux.say(ctx, t, append([]string{"send-keys", "-t", self.session, "-X"}, words...)...)
	}
	return self.tmux.say(ctx, t, "show-buffer")
}

// SCRUB-12 inside tmux. A token stands in two consoles there, in the raw events that `ur harness --json` printed in one of
// the panes before its console opened, and in a line Dana copied. She redacts it on her phone: it leaves both panes and
// the consoles' own scrollback, and the pane that only ever held a console keeps it nowhere. tmux's history and its
// paste buffers stay as they were, which the phone's result names. What she then types at `ur redact` in a pane never
// enters tmux at all.
func TestE2eUserScrub12Tmux(t *testing.T) {
	requireUserScrubTmux(t)
	closing := newUserScrubDeskClose(t, "SCRUB-12")
	const wordKind = "the crew's door word"
	closing.settings.Privacy.UnshownKindReasons[wordKind] = "she types it at ur redact, which does not echo it, and the case holds the pane to that"
	const name = "closing"
	args := &userParDeskArgs{Who: "dana", Close: closing, Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)}, Device: userRedactSharing}
	withUserParDesk(t, "SCRUB-12", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		laptop := desk.laptop
		shareUserRedact(t, laptop)
		phone := desk.openPhone(ctx, t)
		defer phone.close(t)
		value := func(kind string) *userRedactForms {
			forms := newUserRedactForms(t, desk.stores.CanaryText(kind))
			desk.unreadable.Forbid(kind, []byte(forms.value))
			return forms
		}
		forms, word := value("the closing token"), value(wordKind)
		const (
			openingLine = "First, the panel takes "
			endingLine  = "Last of all, the panel takes "
			prompt      = "Walk me through the closing round."
		)
		lines := []string{openingLine + forms.value}
		for step := 1; step <= 90; step++ {
			lines = append(lines, fmt.Sprintf("Step %d of the closing round.", step))
		}

		agent := laptop.open(ctx, t, "closing-round", userParDeskModelName(name))
		phone.follow(t)
		tmux := newUserScrubTmux(ctx, t, laptop.cli)
		// cat keeps each pane once the last ur in it has ended, as a shell would
		events := tmux.open(ctx, t, "events", agent.Name(), `"$0" harness --json --agent="$1"; "$0" harness --agent="$1"; exec cat`)
		console := tmux.open(ctx, t, "console", agent.Name(), `"$0" harness --agent="$1"; "$0" redact; exec cat`)
		panes := []*userScrubTmuxPane{events, console}
		events.await(ctx, t, "the raw view's greeting", func(kept *userScrubTmuxKept) bool { return strings.Contains(kept.main, "Type to prompt") })
		emptyPrompt := regexp.MustCompile(`(?m)^> *$`)
		console.await(ctx, t, "an empty prompt", func(kept *userScrubTmuxKept) bool {
			return kept.covered && emptyPrompt.MatchString(kept.screen) && strings.Contains(kept.screen, userScrubTmuxPills)
		})
		agent.redactScript(t, desk, prompt, strings.Join(append(lines, endingLine+forms.value), "\n\n"))
		agent.settled(t, agent.prompt(t, prompt))
		events.await(ctx, t, "the token among the raw events", func(kept *userScrubTmuxKept) bool { return len(forms.in(kept.main)) != 0 })
		events.window.press(t, "/quit"+userPar12Enter)
		before := map[*userScrubTmuxPane]*userScrubTmuxKept{}
		for _, pane := range panes {
			before[pane] = pane.await(ctx, t, "the token in the console", func(kept *userScrubTmuxKept) bool {
				return kept.covered && strings.Contains(kept.screen, endingLine+forms.value)
			})
		}
		if len(forms.in(before[events].main)) == 0 {
			t.Fatalf("tmux kept no raw event with the token:\n%s", before[events].main)
		}
		if held := forms.in(before[console].main); len(held) != 0 {
			t.Errorf("a console put the token %v into tmux's history:\n%s", held, before[console].main)
		}
		copied := events.copyLine(ctx, t, endingLine)
		if !strings.Contains(copied, endingLine+forms.value) {
			t.Fatalf("Dana copied %q", copied)
		}
		buffers := tmux.say(ctx, t, "list-buffers")

		// 1. Dana redacts it on the phone
		raw, err := phone.app.Redactions().Redact([]byte(forms.value))
		decided := userReviewJson[sidecar.RedactionDecided](t, raw, err)
		if len(decided.EntryIds) != 1 || len(forms.in(raw)) != 0 {
			t.Fatalf("the phone redacted %s", raw)
		}
		for _, pane := range panes {
			pane.await(ctx, t, "the marker in the token's place", func(kept *userScrubTmuxKept) bool {
				return kept.covered && strings.Contains(kept.screen, endingLine+userRedactMarker)
			})
			pane.page(ctx, t, "\x1b[5~", openingLine+userRedactMarker)
			pane.page(ctx, t, "\x1b[6~", endingLine+userRedactMarker)
		}

		// 2. what tmux keeps is as it was: a console that cleared the terminal's scrollback would have emptied it, and one
		// that drew on the main screen would have filled it
		for _, pane := range panes {
			kept := pane.kept(ctx, t)
			if held := forms.in(kept.screen); len(held) != 0 {
				t.Errorf("the console in tmux's window %s still shows the token %v:\n%s", pane.session, held, kept.screen)
			}
			if kept.main != before[pane].main {
				t.Errorf("the redaction changed tmux's history of the window %s from\n%s\nto\n%s", pane.session, before[pane].main, kept.main)
			}
			sent := pane.window.sentWhole()
			_, after, _ := strings.Cut(sent, userRedactMarker)
			if held := forms.in(after); len(held) != 0 {
				t.Errorf("tmux painted the token %v again in the window %s after its marker", held, pane.session)
			}
			if strings.Contains(sent, "\x1b[3J") {
				t.Errorf("the scrollback of the terminal around tmux's window %s was cleared", pane.session)
			}
		}
		if now := tmux.say(ctx, t, "show-buffer"); now != copied || tmux.say(ctx, t, "list-buffers") != buffers {
			t.Errorf("the redaction changed tmux's paste buffers, whose newest holds %q", now)
		}
		// so the result has to name both
		if decided.Unreached != userRedactOutside {
			t.Errorf("the phone's result names %q as out of reach while tmux's history and paste buffer hold the token, want %q", decided.Unreached, userRedactOutside)
		}
		desk.outage(ctx, t, desk.repo(ctx, t, map[string]string{"round.md": desk.canary("the closing round") + "\n"}), "round.md")

		// each console closes, and its pane has its main screen again with nothing of the console on it
		events.window.press(t, userPar12Detach)
		uncovered := func(kept *userScrubTmuxKept) bool { return !kept.covered }
		if left := events.await(ctx, t, "its main screen again", uncovered); left.main != before[events].main {
			t.Errorf("the console that closed left in tmux\n%s\nwhere there was\n%s", left.main, before[events].main)
		}
		// the other pane goes on with ur redact, where Dana types what nobody may read there
		console.window.press(t, userPar12Detach)
		shows := func(text string) func(kept *userScrubTmuxKept) bool {
			return func(kept *userScrubTmuxKept) bool {
				return !kept.covered && strings.Contains(kept.main, strings.TrimSpace(text))
			}
		}
		console.await(ctx, t, "the question for the string", shows(userRedactValuePrompt))
		console.window.press(t, word.value+userPar12Enter)
		console.await(ctx, t, "the question whether she is sure", shows(userRedactSurePrompt))
		console.window.press(t, "y"+userPar12Enter)
		kept := console.await(ctx, t, "the places ur cannot reach", shows(userRedactOutside))
		for what, hidden := range map[string]*userRedactForms{"the token": forms, "the word": word} {
			if held := hidden.in(kept.main); len(held) != 0 {
				t.Errorf("tmux holds %s %v of a pane that never showed it outside a console:\n%s", what, held, kept.main)
			}
		}
		if held := word.in(console.window.sentWhole()); len(held) != 0 {
			t.Errorf("the terminal echoed the word %v that Dana typed at ur redact", held)
		}
		for _, pane := range panes {
			pane.window.leave(ctx, t)
		}
		agent.finish(t)
	})
}
