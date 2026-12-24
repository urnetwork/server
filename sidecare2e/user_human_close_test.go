//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How HUMAN's cases end in the shared close (INTEGRATION.md 10.3): what Dana's private dialogs said, what her agent's run
// shows on each device, and that each call she answered reached its service once.

package sidecare2e

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

const (
	// Why no device shows what a person types into a private dialog.
	userHumanUnshown = "it is typed into a private dialog, which says what it is for: each screen has its stand-in, and the case looks for the value on all of them"
	// The request a service took from a call of an agent's.
	userHumanSentEffect = "request the service took"
	// How a stand-in begins, wherever a run is shown.
	userHumanStandIn = "⟦ask:"
)

// A value Dana types and no screen, store, log or model may hold.
func (self *userHumanWorld) typed(kind string) string {
	self.closing.settings.Privacy.UnshownKindReasons[kind] = userHumanUnshown
	return self.privacy.CanaryText(kind)
}

// States the requests her registry took for path, over the case.
func (self *userHumanWorld) sent(path string, count int) {
	for index := range count {
		self.closing.Effects().Did(userHumanSentEffect, fmt.Sprintf("%s %d", path, index+1))
	}
}

// Every request the registry took, each path's own numbered.
func (self *userHumanRegistry) sent() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	pathCounts, sent := map[string]int{}, []string{}
	for _, request := range self.requests {
		pathCounts[request.Path]++
		sent = append(sent, fmt.Sprintf("%s %d", request.Path, pathCounts[request.Path]))
	}
	return sent
}

// Keeps a private dialog as the phone shows it.
func showUserHumanDialog(closing *caseClose, shown *sdk.SidecarHumanInputSnapshot) {
	if shown.PendingCount == 0 {
		return
	}
	fields := []string{}
	for index := range shown.Fields.Len() {
		field := shown.Fields.Get(index)
		fields = append(fields, field.Kind+" "+field.Label)
	}
	closing.Screens().Showed("phone", "a private dialog", strings.Join(append(fields,
		shown.AgentName, shown.Task, shown.Tool, shown.Call, shown.Destination, shown.Warning, shown.Provider, shown.Label, shown.Egress), "\n"))
}

// Holds the case's close to end: the phone has closed, and the laptop reads the log.
func (self *userHumanWorld) endCase(ctx context.Context, t testing.TB) {
	t.Helper()
	closing, laptop := self.closing, self.owner
	for _, agent := range self.agents {
		shown := strings.Join(agent.events(), "\n")
		closing.Screens().Showed("phone", "the agent's run", shown)
		// an agent that asks for nothing private has no stand-in to show
		if strings.Contains(shown, userHumanStandIn) {
			closing.Screens().Says("phone", "the agent's run", userHumanStandIn)
		}
	}
	closing.Effects().Read(userHumanSentEffect, func(context.Context) ([]string, error) { return self.registry.sent(), nil })
	names := map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop", self.phoneId: "phone"}
	closing.expect(&caseNetwork{
		network: self.network.T3Network, client: laptop.Follower().Client(), deviceNames: names,
		draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, statements: slices.Concat(userHumanStatements, self.statements),
	})
	closing.finish(ctx, t)
}

// Holds a room's close to end: build1 started once, and each value Dana typed is looked for everywhere.
func (self *userHumanRoom) endCase(ctx context.Context, t testing.TB) {
	t.Helper()
	capture := self.closing.currentCapture()
	for _, kind := range slices.Sorted(maps.Keys(self.values)) {
		self.closing.settings.Privacy.UnshownKindReasons[kind] = userHumanUnshown
		self.closing.Plant(capture, kind, self.values[kind])
	}
	// each dialog names the enclave the value goes to
	self.closing.Screens().Says("phone", "a private dialog", userHumanRoomName)
	self.finishClose(ctx, t, self.closing, self.room)
}

// What every such case's network signs before its agents start: her phone's admission, her vault, her presence key.
var userHumanStatements = []string{}
