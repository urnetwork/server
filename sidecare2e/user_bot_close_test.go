//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What BOT-1 to BOT-5 tell the shared close (case_close_test.go): the words a person used, which no server may hold, and
// each event a view of theirs showed.
package sidecare2e

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Every event one view of an app has shown, in its order.
type userBotScreen struct {
	stateLock sync.Mutex
	lines     []string
}

// The app's listener.
func (self *userBotScreen) OnEvent(eventJson string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, eventJson)
}

// All of it, an event a line.
func (self *userBotScreen) text() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.lines, "\n")
}

// Keeps what view shows from here on as device's screen what, and holds it to each word of parts at the close. A caller
// that gives none says them as its steps come.
func showUserBotView(t testing.TB, closing *caseClose, device, what string, view *sdk.SidecarHarness, parts ...string) {
	t.Helper()
	screen := &userBotScreen{}
	subscription := view.AddListener(screen)
	t.Cleanup(subscription.Close)
	screens := closing.Screens()
	screens.Reads(device, what, func(context.Context) (string, error) { return screen.text(), nil })
	if 0 < len(parts) {
		screens.Says(device, what, parts...)
	}
}

// What a command printed on device, which must say each of parts.
func showUserBotOutput(closing *caseClose, device, what, output string, parts ...string) {
	screens := closing.Screens()
	screens.Showed(device, what, output)
	screens.Says(device, what, parts...)
}

// What one model was sent and answered, as its own machine shows it.
func showUserBotAgents(closing *caseClose, device, what string, texts []string, parts ...string) {
	showUserBotOutput(closing, device, what, strings.Join(texts, "\n"), parts...)
}

// A default world's network, whose devices never sync a repo's files: the statements it holds are statements, in order. Its
// transfer paid at least for the words its devices kept there, and for its config where they kept none.
func expectUserBotNetwork(closing *caseClose, network *WorldNetwork, kept []string, deviceNames map[sidecar.Id]string, statements ...string) {
	closing.expect(&caseNetwork{
		network: network.T3Network, client: network.Owner().Sidecar().ConfigFollower().Client(), deviceNames: deviceNames, statements: statements,
		draws: map[string]int64{sidecar.QuotaMeterEvs: int64(max(1, len(strings.Join(kept, ""))))},
	})
}

// Keeps what agent shows whoever has it open on device from here on, as that device's screen what, and holds it to each of
// parts at the close.
func showUserBotAgent(t testing.TB, closing *caseClose, device, what string, agent sidecar.HarnessAgent, parts ...string) {
	t.Helper()
	screen := &userBotScreen{}
	t.Cleanup(agent.Subscribe(func(event *sidecar.HarnessEvent) {
		line, err := event.Json()
		if err != nil {
			t.Errorf("show a %s event: %v", event.Type, err)
			return
		}
		screen.OnEvent(string(line))
	}))
	screens := closing.Screens()
	screens.Reads(device, what, func(context.Context) (string, error) { return screen.text(), nil })
	screens.Says(device, what, parts...)
}

// Plants a person's own words by their kind.
func plantUserBotWords(closing *caseClose, kindTexts map[string][]string) {
	capture := closing.currentCapture()
	for kind, texts := range kindTexts {
		for _, text := range texts {
			closing.Plant(capture, kind, text)
		}
	}
}
