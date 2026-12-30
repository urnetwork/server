//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// How HUMAN's cases end in the shared close (INTEGRATION.md 10.3): what Dana's private dialogs said, what her agent's run
// shows on each device, and that each call she answered reached its service once.

package sidecare2e

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// Why no device shows what a person types into a private dialog.
	userHumanUnshown = "it is typed into a private dialog, which says what it is for: each screen has its stand-in, and the case looks for the value on all of them"
	// The request a service took from a call of an agent's.
	userHumanSentEffect = "request the service took"
)

// How a stand-in begins, wherever a run is shown: a value the person is asked for, and one she saved.
var userHumanStandIns = []string{"⟦ask:", "⟦secret:"}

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

// States that her registry never took a request for path: Dana declined the call, or was never asked about it.
func (self *userHumanWorld) neverSent(path string) {
	self.closing.Effects().Refused(userHumanSentEffect, path+" 1")
}

// Leaves out what is sent once: the case calls no service of Dana's, for reason.
func (self *userHumanWorld) sendsNothing(reason string) {
	self.closing.leaveOut(reason, sidecartest.CaseCheckOnce)
}

// States the repos an agent of this name keeps on its device: the device's list of agents, with its first agent, and the
// agent's own, once for its name.
func (self *userHumanWorld) keepsAgent(device, name string) {
	list, own := "repo_create(agents) by "+device, "repo_create(agent) by "+device
	if self.agentNames == nil {
		self.agentNames = map[string]bool{}
		self.statements = append(self.statements, list)
	}
	if !self.agentNames[device+"/"+name] {
		self.agentNames[device+"/"+name] = true
		self.statements = append(self.statements, own)
	}
}

// Keeps all a terminal of Dana's was sent, as her laptop showed it and for the close's scan.
func (self *userHumanWorld) showsTerminal(what, sent string, says ...string) {
	self.privacy.Add(sidecartest.PrivacyClassMcp, what, []byte(sent))
	self.closing.Screens().Showed("laptop", what, sent)
	if len(says) != 0 {
		self.closing.Screens().Says("laptop", what, says...)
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
		shown.Agent, shown.Task, shown.Tool, shown.Call, shown.Destination, shown.DestinationFlag, shown.Resembles, shown.Provider, shown.Label, shown.Egress), "\n"))
}

// Holds the case's close to end: the phone has closed, and the laptop reads the log.
func (self *userHumanWorld) endCase(ctx context.Context, t testing.TB) {
	t.Helper()
	closing, laptop := self.closing, self.owner
	for _, agent := range self.agents {
		shown := strings.Join(agent.events(), "\n")
		closing.Screens().Showed("phone", "the agent's run", shown)
		// an agent that asks for nothing private has no stand-in to show
		for _, standIn := range userHumanStandIns {
			if strings.Contains(shown, standIn) {
				closing.Screens().Says("phone", "the agent's run", standIn)
			}
		}
	}
	closing.Effects().Read(userHumanSentEffect, func(context.Context) ([]string, error) { return self.registry.sent(), nil })
	names := map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop", self.phoneId: "phone"}
	client := laptop.Follower().Client()
	// the phone's admission, the vault, her presence key and the registry's sealed connection come before any agent. The
	// phone may take a vault of its own away again while the last two are filed
	first := lostVaultEntries(ctx, t, client, laptop.MemberId, names)
	registered := client.State().RegisteredKey(self.person.keyId)
	if registered == nil {
		t.Fatal("the log holds no registration of Dana's presence key")
	}
	acl, err := client.State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	sealedAt := uint64(math.MaxUint64)
	for _, repoId := range acl.RepoIds() {
		if repo := acl.Repo(repoId); repo.GetKind() == protocol.RepoKind_REPO_KIND_SECRET {
			sealedAt = min(sealedAt, userRepoCreatedAt(repo))
		}
	}
	first = append(first, &userLogEntry{statement: "key_register by phone", n: registered.GetAt()},
		&userLogEntry{statement: "repo_create(secret) by laptop", n: sealedAt})
	slices.SortStableFunc(first, func(a *userLogEntry, b *userLogEntry) int { return cmp.Compare(a.n, b.n) })
	statements := []string{"sidecar_admit by laptop"}
	for _, entry := range first {
		statements = append(statements, entry.statement)
	}
	statements = append(statements, self.statements...)
	// the epoch file holds its key's public half on purpose, to seal new records while the phone is locked
	epochs := fmt.Sprintf("%s net/%s/ingest/spool-epoch/", self.phone.settings.StateDir, self.network.NetworkId)
	if err := closing.currentCapture().ExpectCredential("spool_public_key", sidecartest.PrivacyClassStore, epochs); err != nil {
		t.Fatal(err)
	}
	closing.expect(&caseNetwork{
		network: self.network.T3Network, client: client, deviceNames: names,
		draws: map[string]int64{sidecar.QuotaMeterEvs: 1}, statements: statements,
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
