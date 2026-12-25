//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The desk ATTACH-7, ATTACH-8 and ATTACH-9 sit at: Dana's phone and laptop in
// Ana's team, on one clock the case moves, with recorded harnesses that run the
// hooks `ur install` wrote. BOT-6's desk has the rest of the journey.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
)

const (
	// where a chaos run loses EVS: not while a session is attached, since one
	// that cannot check its claim at the store is withdrawn (QD-2166)
	userAttachBeforeSessions = "before the sessions open"

	// Longer than the case moves its clock, so no step of it ends a claim.
	userAttachClaim = time.Hour
)

// What one case asks of the desk.
type userAttachDeskSettings struct {
	CaseId string
	// The harnesses `ur install` sets up before the case starts.
	Installed []string
	// The paths of Claude Code opened beside its hook path.
	Paths []string
	// Changes the settings of Dana's two devices, nil for none.
	Configure func(*sidecar.SidecarSettings)
}

// Dana's desk with its team and the clock that the relays' waits follow.
type userAttachDesk struct {
	*userBot6Desk
	team  *userFlTeam
	clock *parClock
}

// Puts a device's sessions on the case's clock. A step of it ends no claim, nor
// a check of one that was at the store when the clock moved: a session that
// cannot check its claim is withdrawn (QD-2166).
func userAttachClock(core *sidecar.SidecarSettings, clock *parClock) {
	core.Clock = clock
	if core.Harness == nil {
		core.Harness = sidecar.DefaultHarnessSettings()
	}
	core.Harness.SessionClaimDuration, core.Harness.SessionClaimMaxDuration = userAttachClaim, userAttachClaim
	core.Harness.SessionClaimRenewAfter, core.Harness.SessionClaimTimeout = userAttachClaim/2, userAttachClaim/2
}

// Has api date its answers, as every http server does. The case's clock moves by more than a DPoP proof may be off, and
// only an answer's Date tells a device so: without one api refuses each of its proofs for good (§7.4, QD-757).
func userAttachAnswers(world *WorldSettings) {
	world.T3.Sidecar.DateAnswers = true
}

// Runs one case at the desk, and its shared close after it.
func withUserAttachDesk(t *testing.T, settings *userAttachDeskSettings, run func(context.Context, testing.TB, *userAttachDesk)) {
	t.Helper()
	schedule := readUserBotSchedule(t, settings.CaseId, []string{"default"}, []string{userAttachBeforeSessions})
	t.Cleanup(func() { schedule.report(t) })
	closing := newUserFlRunClose(t, settings.CaseId)
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	openUserFlHarnessPaths(t)
	for _, path := range settings.Paths {
		sidecar.OpenAttachedReleaseForTest(t, strings.Repeat("a7", 20), sidecar.AttachedReleasePathForTest{
			Binary: userFlClaude, Version: userFlHarnessClients[userFlClaude].Version, Path: path})
	}
	texts := userFlHarnessDisclosures(t)
	runUserFlWorld(t, closing, texts, userAttachAnswers, func(ctx context.Context, t testing.TB, world *teeComputeWorld) {
		clock := newParClock()
		team := newUserFlTeam(t, ctx, world, executable)
		team.configure = func(_ string, core *sidecar.SidecarSettings) {
			userAttachClock(core, clock)
			if settings.Configure != nil {
				settings.Configure(core)
			}
		}
		devices := team.join(t, ctx, world, "dana", "dana-phone", "dana-laptop")
		dana := setUpUserFlMember(t, ctx, world, nil, devices...)
		dana.closeRuns(closing)
		desk := &userAttachDesk{team: team, clock: clock, userBot6Desk: &userBot6Desk{world: world, closing: closing, dana: dana,
			phone: newUserFlPhone(t, ctx, executable, devices[0]), laptop: newUserFlLaptop(t, ctx, executable, devices[1], nil)}}
		for _, binary := range settings.Installed {
			desk.laptop.install(t, ctx, binary)
		}
		desk.phone.teeOnly(t, false)
		vaultId, path := userFlModelsFile(t, ctx, desk.phone.device)
		schedule.at(ctx, t, world.World, userAttachBeforeSessions, func(ctx context.Context) (string, error) {
			var body strings.Builder
			file, err := desk.phone.device.Sidecar().EvsClient().Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &body)
			if err != nil {
				return "", err
			}
			return file.PushId.String() + " " + body.String(), nil
		})
		run(ctx, t, desk)
		desk.checkOrigins(t, ctx)
		requireUserFlBrokerIdle(t, world)
		closing.finish(ctx, t)
		schedule.finish(t)
	})
}

// Gives the close what Dana's terminal shows of a run, which must say each of
// says.
func (self *userAttachDesk) show(ctx context.Context, t testing.TB, what, run string, says ...string) {
	t.Helper()
	self.closing.Screens().Showed("phone", what, self.command(t, ctx, nil, says, "show", run))
	self.closing.Screens().Says("phone", what, says...)
}

// Opens Claude Code on the laptop. Dana reads and accepts its harness's
// disclosure on her phone.
func (self *userAttachDesk) openClaude(ctx context.Context, t testing.TB) *userFlSession {
	t.Helper()
	claude := self.laptop.open(t, ctx, userFlClaude, userFlClaudeSession, "claude")
	offer := userFlOfferOf(t, self.phone.awaitOffers(t, ctx, userFlClaudeSession), userFlClaudeSession)
	shown, err := self.phone.app.Disclosures()
	if err != nil || !strings.Contains(shown, strconv.Quote(offer.Disclosure.Id)) {
		t.Fatalf("the phone shows no notice for %s: %v", offer.Disclosure.Id, err)
	}
	if err := self.phone.app.AckDisclosure(offer.Disclosure.Id); err != nil {
		t.Fatalf("accept %s: %v", offer.Disclosure.Id, err)
	}
	awaitUserHelp(t, ctx, "the accepted disclosure", func() bool {
		return userFlOfferOf(t, self.phone.offers(t), userFlClaudeSession).Disclosure.Acknowledged
	})
	return claude
}

// Sends a task to a session with the choice Dana makes for a busy one.
func (self *userAttachDesk) choose(t testing.TB, sessionId, task string, choice sidecar.HarnessWhenBusy) string {
	t.Helper()
	run, _ := self.request(t, map[string]any{"offer": userFlOfferOf(t, self.phone.offers(t), sessionId).Id, "task": task, "when_busy": string(choice)})
	if run == "" {
		t.Fatalf("the task to %s opened no run", sessionId)
	}
	return run
}

// Waits for every field of the phone's card of a run to pass ready.
func (self *userAttachDesk) card(ctx context.Context, t testing.TB, run, what string, ready func(*sidecar.DaemonRunCard) bool) *sidecar.DaemonRunCard {
	t.Helper()
	return awaitUserAttachCard(ctx, t, &userPar12Runs{runs: self.phone.app.HarnessRuns()}, run, what, ready)
}

// Waits for a run's card on the asking device to pass ready.
func awaitUserAttachCard(ctx context.Context, t testing.TB, runs *userPar12Runs, run, what string, ready func(*sidecar.DaemonRunCard) bool) *sidecar.DaemonRunCard {
	t.Helper()
	var last *sidecar.DaemonRunCard
	defer func() {
		if t.Failed() {
			t.Logf("the card of %s last read %+v", run, last)
		}
	}()
	awaitUserHelp(t, ctx, "the card of "+run+" "+what, func() bool {
		raw, err := runs.runs.List()
		if err != nil {
			t.Fatalf("list the asking device's runs: %v", err)
		}
		cards := []*sidecar.DaemonRunCard{}
		if err := json.Unmarshal([]byte(raw), &cards); err != nil {
			t.Fatalf("read the asking device's runs %s: %v", raw, err)
		}
		index := slices.IndexFunc(cards, func(card *sidecar.DaemonRunCard) bool { return card.Id == run })
		if index < 0 {
			return false
		}
		last = cards[index]
		return ready(last)
	})
	return last
}

// The run's thread as the phone verifies it.
func (self *userAttachDesk) thread(ctx context.Context, t testing.TB, run string) *sidecar.AgentThreadRead {
	t.Helper()
	threads := userFlThreads(t, ctx, self.phone.device)
	index := slices.IndexFunc(threads, func(thread *sidecar.AgentThreadRead) bool { return thread.Thread.String() == run })
	if index < 0 {
		t.Fatalf("no thread has the id of run %s", run)
	}
	return threads[index]
}

// Has the session ask to run a command its settings don't allow, and answers
// the prompt the phone then shows.
func (self *userAttachDesk) ask(ctx context.Context, t testing.TB, session *userFlSession, run, command, before string) *userBot6Card {
	t.Helper()
	session.call(t, &userFlHarnessCall{Op: "guard", Text: command})
	card := self.await(t, ctx, run, "shows the prompt", func(card *userBot6Card) bool {
		return card.State == "waiting" && card.Prompt != nil && card.Prompt.Id != before
	})
	if !card.Prompt.Relayed || !card.Prompt.Local || !card.Prompt.Personal || card.Prompt.Device != self.laptop.device.Name ||
		!strings.Contains(card.Prompt.Text, strconv.Quote(command)) {
		t.Errorf("the phone shows the prompt %+v for %q", card.Prompt, command)
	}
	return card
}

// Dana's answer to one prompt, from her phone's app.
func (self *userAttachDesk) answer(t testing.TB, run, prompt string, allow bool) error {
	t.Helper()
	return self.phone.app.HarnessRuns().Answer(string(userProgramJson(t, map[string]any{"run": run, "prompt": prompt, "allow": allow})))
}

// The laptop's approval gate with the daemon's own evidence of what a harness
// asked its person, as the daemon composes the two (D-MCP-14).
func (self *userAttachDesk) installGate(ctx context.Context, t testing.TB) *sidecar.ApprovalGate {
	t.Helper()
	device := self.laptop.device
	running, follower := device.Sidecar(), device.t3.Follower()
	settings := mcp.NewMcpServerSettings(device.settings, sidecar.Version)
	store := mcp.NewHarnessEvidenceStore(settings.Ingest, settings.Clock)
	store.Install(self.laptop.server)
	states := func() (*sidecar.ConfigApprovalStates, error) {
		return sidecar.NewConfigApprovalStates(follower.Client().State(), false, follower.AclLocal())
	}
	gate, remove, err := running.InstallApprovalGate(&sidecar.ApprovalGateSources{
		Grants: follower.AclEngine(),
		States: func() (sidecar.ApprovalStates, error) { return states() },
		Harness: mcp.NewHarnessEvidence(&mcp.HarnessEvidenceArgs{Store: store, NetworkId: running.Identity().NetworkId, Signer: running,
			States: func() (sidecar.HarnessStates, error) { return states() }, Runs: running, Record: self.dana.records[1].Writer()}),
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(self.world.T3().Context())
	var lifetime sync.WaitGroup
	self.world.T3().OnClose(func() {
		cancel()
		lifetime.Wait()
		remove()
	})
	if _, err := gate.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	lifetime.Go(func() {
		gate.Inbox().Run(runCtx)
	})
	return gate
}
