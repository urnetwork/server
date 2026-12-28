//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-7: which sessions Dana's laptop offers her phone, who sees them, how long an offer lasts and what a run says of
// itself while it works. The harnesses are recorded at their hooks and relays: a live path opens only on a live run
// against the vendor's own binary, which no test here is.
package sidecare2e

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// where a chaos run loses EVS: not while a session is attached, since one that cannot check its claim is withdrawn
	scope7BeforeSessions = "before any session is offered"
	scope7AfterSessions  = "after the sessions closed"

	// what the terminal says of a run for a harness with no session it may go to
	scope7NoSession = "no open matching session"
)

// Every way each harness has to take a run (section 7.12), best first.
var scope7Paths = map[string][]string{
	"claude":  {"channel", "mod", "hook"},
	"codex":   {"app-server", "queue", "hook"},
	"grok":    {"monitor", "hook"},
	"agy":     {"sidecar", "pull", "hook"},
	"gemini":  {"hook"},
	"copilot": {"notification", "hook"},
}

// The harnesses version 1 opens with, and the two that join later (CO-145).
var (
	scope7Launch = []string{"claude", "codex", "grok", "agy"}
	scope7Later  = []string{"gemini", "copilot"}
)

// An offer with when its device last wrote it.
type scope7Offer struct {
	userFlOffer
	Closed    bool  `json:"closed"`
	UpdatedMs int64 `json:"updated_ms"`
}

// Dana's desk in Acme's network, where Ana is a member too, beside Dana's own network at home.
type scope7Desk struct {
	*userPar12Desk
	closing                 *caseClose
	laptopClock, phoneClock *parClock
	// Dana's phone at work, Ana's laptop there and Dana's laptop at home.
	dana, ana, home *userFlPhone
	sessions        map[string]*userPar12Session
}

// Runs a test on Dana's laptop and phone in Ana's Team and on her other network, on clocks the case moves.
func withScope7Desk(t *testing.T, closing *caseClose, run func(context.Context, testing.TB, *scope7Desk)) {
	t.Helper()
	requireUserSdkFixture(t)
	disclosures := readSafetySettingsDisclosureFixture(t)
	executable := buildUserGatewayUr(t)
	runExtendedSafetyDisclosureWorld(t, &directComputeExtension{}, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		desk := &scope7Desk{closing: closing, laptopClock: newParClock(), phoneClock: newParClock(), sessions: map[string]*userPar12Session{}}
		compute := &teeComputeWorld{directComputeWorld: world}
		team := newUserFlTeam(t, ctx, compute, executable)
		team.configure = func(name string, settings *sidecar.SidecarSettings) {
			if settings.Skill == nil {
				settings.Skill = sidecar.DefaultSkillSettings()
			}
			settings.Skill.SetClockForTest(desk.phoneClock)
			if strings.HasPrefix(name, "dana-laptop") {
				settings.Skill.SetClockForTest(desk.laptopClock)
				if settings.Harness == nil {
					settings.Harness = sidecar.DefaultHarnessSettings()
				}
				// the case moves the laptop's clock by hours while its sessions stay open
				settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = 24*time.Hour, 24*time.Hour
				// and a read under way as it moves has not waited those hours for the store
				settings.Harness.SessionClaimTimeout = 24 * time.Hour
			}
		}
		devices := team.join(t, ctx, compute, "dana", "dana-laptop", "dana-phone")
		member := &WorldNetwork{T3Network: team.T3Network, Clients: []*sidecart3.T3Device{devices[0].t3, devices[1].t3}}
		vaultId, err := createWorldMemberVault(ctx, member)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, member, vaultId)
		desk.userPar12Desk = openUserPar12Desk(ctx, t, world, member, vaultId, disclosures, executable, userBot6Harnesses)
		desk.dana, desk.ana = newUserFlPhone(t, ctx, executable, devices[1]), newUserFlPhone(t, ctx, executable, team.ana)

		// Dana's other network is the one her account came with
		people := team.Members()
		person := people[len(people)-1].WorldPerson
		home, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{Name: "dana-home", NetworkId: person.PersonalNetworkId, OwnerUserId: person.UserId,
			OwnerMemberId: sidecar.Id(person.UserId), Root: person.PersonalRoot})
		if err != nil {
			t.Fatal(err)
		}
		if err := worldNameHostedStore(ctx, home.NetworkId, true); err != nil {
			t.Fatal(err)
		}
		added, err := home.AddSidecars(ctx, 1, world.configureDirectDevice)
		if err != nil {
			t.Fatal(err)
		}
		if err := home.Bootstrap(ctx, added[0]); err != nil {
			t.Fatal(err)
		}
		opened := userFlDevicesOf(t, added...)
		homeVaultId, err := createWorldMemberVault(ctx, &WorldNetwork{T3Network: home, Clients: added})
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, &WorldNetwork{T3Network: home, Clients: added}, homeVaultId)
		desk.home = newUserFlPhone(t, ctx, executable, opened[0])
		run(ctx, t, desk)
	})
}

// The harness as BOT-6 has it.
func scope7Harness(binary string) *userPar12Harness {
	return userBot6Harnesses[slices.IndexFunc(userBot6Harnesses, func(harness *userPar12Harness) bool { return harness.binary == binary })]
}

// What the phone reads of the open sessions now.
func (self *scope7Desk) offers(t testing.TB) map[string]scope7Offer {
	t.Helper()
	raw, err := self.dana.app.HarnessRuns().Offers()
	if err != nil {
		t.Fatalf("list the sessions the phone may use: %v", err)
	}
	listed := []scope7Offer{}
	if err := json.Unmarshal([]byte(raw), &listed); err != nil {
		t.Fatalf("read the offers %s: %v", raw, err)
	}
	offers := map[string]scope7Offer{}
	for _, offer := range listed {
		offers[strings.TrimPrefix(offer.Session, "recorded-")] = offer
	}
	return offers
}

// Waits until the phone reads offers of exactly these harnesses' sessions, and says the same on every surface.
func (self *scope7Desk) offered(ctx context.Context, t testing.TB, binaries ...string) map[string]scope7Offer {
	t.Helper()
	names := []string{}
	for _, binary := range binaries {
		names = append(names, "recorded-"+binary)
	}
	self.dana.awaitOffers(t, ctx, names...)
	if rows := userFlHarnessRows(self.dana.picker(t, false)); len(rows) != len(binaries) {
		t.Fatalf("the phone's picker shows the sessions %v, want those of %v", rows, binaries)
	}
	listed := self.dana.cli.converse(ctx, nil, "models", "--harness")
	if listed.err != nil {
		t.Fatalf("ur models --harness: %v\n%s", listed.err, listed.output)
	}
	for binary, name := range userBot6HarnessNames {
		if strings.Contains(listed.output, name) != slices.Contains(binaries, binary) {
			t.Fatalf("ur models --harness on the phone and %s: want only the sessions of %v\n%s", name, binaries, listed.output)
		}
	}
	return self.offers(t)
}

// Dana opens a session whose harness has only these ways to take a run, and it is offered to nobody.
func (self *scope7Desk) refused(ctx context.Context, t testing.TB, why string, harness *userPar12Harness, networkId sidecar.Id, paths ...string) {
	t.Helper()
	session := newUserPar12Session(t, self.host, self.laptop, 40, harness)
	session.name += "-refused"
	session.hook.Session = session.name
	session.relay.NetworkId, session.hook.NetworkId = networkId, networkId
	if err := session.start(ctx, paths...); err == nil {
		t.Fatalf("%s: the %s session is offered over %v", why, harness.binary, paths)
	}
}

// Nobody but Dana at work sees her sessions: not Ana beside her and not Dana herself in her other network.
func (self *scope7Desk) checkUnseen(ctx context.Context, t testing.TB) {
	t.Helper()
	for who, phone := range map[string]*userFlPhone{"Ana": self.ana, "Dana in her other network": self.home} {
		if seen, err := phone.app.HarnessRuns().Offers(); err == nil && strings.TrimSpace(seen) != "[]" && strings.TrimSpace(seen) != "null" {
			t.Fatalf("%s sees Dana's sessions: %s", who, seen)
		}
		for _, args := range [][]string{{"models", "--harness"}, userFlRunArgs("opus 5.5", "Name the slow pages.")} {
			ended := phone.cli.converse(ctx, nil, args...)
			if args[0] == "run" && ended.err == nil || strings.Contains(ended.output, "recorded-") || strings.Contains(ended.output, "[y/N]") ||
				strings.Contains(ended.output, "dana-laptop") {
				t.Fatalf("ur %v of %s: %v\n%s", args, who, ended.err, ended.output)
			}
		}
		// neither holds the key the offers are sealed under
		if _, err := phone.device.Sidecar().EvsClient().Repo(self.vaultId).List(ctx, &sidecar.EvsReadArgs{Path: "offers", NoWait: true}); err == nil {
			t.Fatalf("%s lists the files of Dana's open sessions", who)
		}
	}
}

// Time goes by on both of Dana's devices.
func (self *scope7Desk) pass(step time.Duration) {
	// the phone first: it reads no offer written after its own time
	self.phoneClock.advance(step)
	self.laptopClock.advance(step)
}

// The run's reminders and the prompts and answers about it in its thread, as the phone reads them.
func (self *scope7Desk) progress(ctx context.Context, t testing.TB, run string) (ops []string, reminded []time.Time) {
	t.Helper()
	for _, thread := range userFlThreads(t, ctx, self.dana.device) {
		if thread.Thread.String() != run {
			continue
		}
		for _, read := range thread.Messages {
			step := read.Message.Run
			if step == nil {
				t.Fatalf("the run's thread holds a message of no step: %+v", read.Message)
			}
			if step.Op == "progress" && step.Text != nil && *step.Text == "still working" {
				reminded = append(reminded, read.Message.Created)
				continue
			}
			ops = append(ops, step.Op)
		}
	}
	return ops, reminded
}

// SCOPE-7. Dana has six harnesses open. A release whose paths passed no live run offers none of them, and one where
// every hook path passed offers the four it launches with, to Dana in that network alone. A session on the gateway is
// not hers to lend. An offer follows its session, is written again every half hour and greys 75 minutes after its
// laptop stopped. A run says each step as it happens and every five minutes that it still works.
func TestE2eUserScope7(t *testing.T) {
	qualification := userParQualificationFor(t, "SCOPE-7", []string{"default"}, scope7BeforeSessions, scope7AfterSessions)
	closing := newCaseClose(t, "SCOPE-7", nil)
	closing.leaveOut("a session's vendor plan pays for its runs, and nothing here calls a model", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case holds each run's steps, in order and once each, and each session's record to the runs it took", sidecartest.CaseCheckRecord)
	withScope7Desk(t, closing, func(ctx context.Context, t testing.TB, desk *scope7Desk) {
		networkId := desk.laptop.Identity().NetworkId
		closing.Effects().Read(userFlRunEffect, func(context.Context) ([]string, error) {
			runs := []string{}
			for _, session := range desk.sessions {
				runs = append(runs, session.started()...)
			}
			return runs, nil
		})
		qualification.at(t, desk.world, scope7BeforeSessions)

		// 1. The release as it ships: no path has passed.
		for binary, paths := range scope7Paths {
			for _, path := range paths {
				desk.refused(ctx, t, "a path no live run passed", scope7Harness(binary), networkId, path)
			}
			desk.refused(ctx, t, "no path a live run passed", scope7Harness(binary), networkId, paths...)
		}
		desk.offered(ctx, t)

		// A release where the hook of all six passed.
		sidecar.OpenAttachedLaunchReleaseForTest(t, userPar12Commit, userPar12Hooks(userBot6Harnesses)...)
		for _, binary := range scope7Later {
			desk.refused(ctx, t, "a harness version 1 does not launch with", scope7Harness(binary), networkId, scope7Paths[binary]...)
		}
		for index, binary := range scope7Launch {
			harness := scope7Harness(binary)
			for _, path := range scope7Paths[binary] {
				if path != "hook" {
					desk.refused(ctx, t, "a path beside the one that passed", harness, networkId, path)
				}
			}
			later := *harness
			later.version = "99.0.0"
			desk.refused(ctx, t, "a release nobody ran", &later, networkId, "hook")
			desk.refused(ctx, t, "a session of her other network", harness, desk.home.device.Sidecar().Identity().NetworkId, "hook")
			desk.sessions[binary], _ = desk.open(ctx, t, 73+index, harness)
		}
		first := desk.offered(ctx, t, scope7Launch...)
		for _, binary := range scope7Launch {
			harness, offer := scope7Harness(binary), first[binary]
			if offer.Harness != userBot6HarnessNames[binary] || offer.Project != harness.project || offer.Name != desk.sessions[binary].model ||
				offer.Device != "dana-laptop" || offer.Closed || !offer.Disclosure.Acknowledged {
				t.Fatalf("%s's session is offered as %+v", binary, offer)
			}
		}
		desk.checkUnseen(ctx, t)

		// Each of the four takes a run, answers it and says so on the phone.
		capture := desk.world.T3().Net().Capture()
		for _, binary := range scope7Launch[1:] {
			session, task, answer := desk.sessions[binary], capture.CanaryText("a run's task")+" Fix the flaky test.", "Fixed by "+userBot6HarnessNames[binary]+"."
			run := desk.phone.start(ctx, t, map[string]any{"offer": first[binary].Id, "task": task, "when_busy": "queue"})
			desk.phone.awaitQueued(ctx, t, session, run, 1, userPar12Waits)
			session.work(ctx, t, run, task, answer)
			if card := desk.phone.await(ctx, t, session, run, "the run's result", userPar12Over); card.State != "finished" || card.Result != answer {
				t.Fatalf("%s's finished run reads %+v, want %q", binary, card, answer)
			}
			session.rest(ctx, t)
			closing.Effects().Did(userFlRunEffect, run)
			closing.Screens().Showed("the laptop", binary+"'s session", task+"\n"+answer)
		}

		desk.gateway(ctx, t)
		desk.working(ctx, t, capture.CanaryText("a run's task")+" Name the slow pages.")
		desk.lasts(ctx, t)

		for binary, session := range desk.sessions {
			if err := desk.host.CloseRelay(ctx, session.relay); err != nil {
				t.Fatalf("close the %s session: %v", binary, err)
			}
		}
		desk.offered(ctx, t)
		qualification.at(t, desk.world, scope7AfterSessions)
		closing.finish(ctx, t)
	})
	qualification.report(t)
}

// 2. A session whose models come through ur's gateway is on no plan of Dana's, so it is offered to nobody: neither where
// its harness has a grant, nor where only a token of another agent's grant was minted under it.
func (self *scope7Desk) gateway(ctx context.Context, t testing.TB) {
	t.Helper()
	grants, err := self.laptop.GatewayGrants()
	if err != nil {
		t.Fatal(err)
	}
	for binary, label := range map[string]string{"codex": "codex", "grok": "reviewer"} {
		session := self.sessions[binary]
		grant, _, err := grants.Make(ctx, &sidecar.GatewayGrantArgs{Harness: binary, AgentLabel: label, AgentId: self.agentIds[binary], Models: []string{"*"}})
		if err != nil {
			t.Fatalf("give %s's %s the gateway: %v", binary, label, err)
		}
		if label != binary {
			// the grant alone is another agent's, and does not speak for this session
			session.show(ctx, t, true)
			self.offered(ctx, t, scope7Launch...)
			shell := sidecar.ProcessIdentity{Pid: 90, StartMillis: 92}
			if _, _, err := grants.Mint(ctx, grant.GrantId, &sidecar.GatewayRunHandle{Process: shell, Above: []sidecar.ProcessIdentity{session.relay.Process}}); err != nil {
				t.Fatalf("mint a token under %s's session: %v", binary, err)
			}
		}
		hook := session.hook
		if err := self.host.Observe(ctx, session.relay, &hook); err == nil {
			t.Fatalf("%s's session goes on being offered on the gateway", binary)
		}
		others := slices.DeleteFunc(slices.Clone(scope7Launch), func(other string) bool { return other == binary })
		self.offered(ctx, t, others...)
		if err := session.start(ctx, "hook"); err == nil {
			t.Fatalf("%s's next session is offered on the gateway", binary)
		}
		self.offered(ctx, t, others...)

		// back on her own plan, it is offered again
		if revoked, err := grants.Revoke(ctx, grant.GrantId); err != nil || !revoked {
			t.Fatalf("take %s's gateway back: %t, %v", binary, revoked, err)
		}
		if err := session.start(ctx, "hook"); err != nil {
			t.Fatalf("open %s's session on Dana's own plan: %v", binary, err)
		}
		self.offered(ctx, t, scope7Launch...)
	}
}

// 3. Claude Code takes a run. The phone reads each step as it happens, then every five minutes of quiet that it still
// works, and nothing in between.
func (self *scope7Desk) working(ctx context.Context, t testing.TB, task string) {
	t.Helper()
	session := self.sessions["claude"]
	run := self.phone.start(ctx, t, map[string]any{"offer": self.offers(t)["claude"].Id, "task": task, "when_busy": "queue"})
	self.phone.awaitQueued(ctx, t, session, run, 1, userPar12Waits)
	session.show(ctx, t, true)
	delivery, err := self.host.Next(ctx, session.relay, session.name, "hook", true)
	if err != nil || delivery == nil || delivery.Thread.String() != run || !strings.HasSuffix(delivery.Text, task) {
		t.Fatalf("the idle session took %+v, want the run %s: %v", delivery, run, err)
	}
	session.show(ctx, t, false)
	self.phone.await(ctx, t, session, run, "the run's start", func(card *sidecar.DaemonRunCard) bool { return card.State == "started" })

	// it asks before it runs a command
	type decision struct {
		answer string
		err    error
	}
	decided := make(chan decision, 1)
	go func() {
		answer, err := self.host.PermissionFor(ctx, session.relay, session.name, "hook", delivery.Thread, "Bash", "go test ./pages", true)
		decided <- decision{answer: answer, err: err}
	}()
	asked := self.phone.await(ctx, t, session, run, "the run's question", func(card *sidecar.DaemonRunCard) bool { return card.State == "waiting" && card.Prompt != nil })
	if asked.Prompt.Text != "go test ./pages" || !asked.Prompt.Relayed {
		t.Fatalf("the phone shows the question %+v", asked.Prompt)
	}
	if err := self.dana.app.HarnessRuns().Answer(string(userProgramJson(t, map[string]any{"run": run, "prompt": asked.Prompt.Id, "allow": true}))); err != nil {
		t.Fatalf("allow the command: %v", err)
	}
	if got := <-decided; got.err != nil || got.answer != "allow" {
		t.Fatalf("the session was answered %q: %v", got.answer, got.err)
	}
	if err := self.host.Resumed(ctx, session.relay, session.name); err != nil {
		t.Fatalf("the command ended: %v", err)
	}
	self.phone.await(ctx, t, session, run, "the run at work again", func(card *sidecar.DaemonRunCard) bool { return card.State == "started" })

	// it asks once more, and Dana answers at the laptop: the phone's card waits until the run says that it goes on
	if answer, err := self.host.PermissionFor(ctx, session.relay, session.name, "hook", delivery.Thread, "Bash", "go vet ./pages", false); err != nil || answer != "" {
		t.Fatalf("the session's own question was answered %q: %v", answer, err)
	}
	asked = self.phone.await(ctx, t, session, run, "the session's own question", func(card *sidecar.DaemonRunCard) bool { return card.State == "waiting" && card.Prompt != nil })
	if asked.Prompt.Text != "go vet ./pages" || asked.Prompt.Relayed {
		t.Fatalf("the phone shows the session's own question as %+v", asked.Prompt)
	}
	if err := self.host.Resumed(ctx, session.relay, session.name); err != nil {
		t.Fatalf("the second command ended: %v", err)
	}
	self.phone.await(ctx, t, session, run, "the run at work after Dana's own answer", func(card *sidecar.DaemonRunCard) bool { return card.State == "started" })

	// a quiet stretch: the laptop looks at its sessions every second and speaks after five minutes
	steps, reminded := self.progress(ctx, t, run)
	if len(reminded) != 0 {
		t.Fatalf("the run said it still works %d times beside its steps", len(reminded))
	}
	self.pass(3 * time.Minute)
	if err := self.host.Working(ctx, session.relay, session.name, "hook"); err != nil {
		t.Fatal(err)
	}
	if _, reminded = self.progress(ctx, t, run); len(reminded) != 0 {
		t.Fatalf("the run said it still works at %v, within five minutes of its start", reminded)
	}
	for count := 1; count <= 3; count++ {
		quiet := 5 * time.Minute
		if count == 1 {
			quiet = 2 * time.Minute
		}
		self.pass(quiet)
		awaitPassiveVaultT3(t, ctx, "the run's next reminder", func(ctx context.Context) (bool, error) {
			_, reminded = self.progress(ctx, t, run)
			return count <= len(reminded), nil
		})
		if err := self.host.Working(ctx, session.relay, session.name, "hook"); err != nil {
			t.Fatal(err)
		}
		if _, reminded = self.progress(ctx, t, run); len(reminded) != count {
			t.Fatalf("the quiet run spoke %d times by its reminder %d", len(reminded), count)
		}
	}
	for index := 1; index < len(reminded); index++ {
		if gap := reminded[index].Sub(reminded[index-1]); gap < 5*time.Minute-time.Second {
			t.Fatalf("two reminders are %v apart", gap)
		}
	}
	// the phone holds all three, and they say nothing of what the run does: its card keeps the last tool and words, which
	// are none (DESIGN-UI.md's T19)
	if card := self.phone.await(ctx, t, session, run, "the quiet run's card", func(*sidecar.DaemonRunCard) bool { return true }); card.State != "started" ||
		card.Tool != "" || card.LastWords != "" {
		t.Fatalf("the working run's card reads %+v", card)
	}

	const answer = "The index page is the slow one."
	if err := self.host.Complete(ctx, session.relay, session.name, "hook", delivery.Thread, answer, "completed", ""); err != nil {
		t.Fatalf("answer the run: %v", err)
	}
	if card := self.phone.await(ctx, t, session, run, "the run's result", userPar12Over); card.State != "finished" || card.Result != answer {
		t.Fatalf("the finished run's card reads %+v", card)
	}
	ended, _ := self.progress(ctx, t, run)
	if want := []string{"request", "queued", "started", "prompt", "answer", "prompt", "progress"}; !slices.Equal(steps, want) || !slices.Equal(ended, append(want, "result")) {
		t.Fatalf("the run's thread says %v and then %v, want %v and its result", steps, ended, want)
	}
	session.rest(ctx, t)
	self.closing.Effects().Did(userFlRunEffect, run)
	self.closing.Screens().Showed("the laptop", "claude's session", task+"\n"+answer)
	self.closing.Screens().Showed("the phone", "the run's card", answer)
	self.closing.Screens().Says("the phone", "the run's card", answer)
	self.closing.Screens().Says("the laptop", "claude's session", answer)
}

// 2. An offer is what its session is now. The laptop writes it again after half an hour, and once the laptop sleeps the
// phone keeps it for 75 minutes from its last writing, then greys it until the laptop is back.
func (self *scope7Desk) lasts(ctx context.Context, t testing.TB) {
	t.Helper()
	session := self.sessions["claude"]
	session.hook.Model, session.model = "claude-sonnet-5", "harness/claude/claude-sonnet-5"
	session.show(ctx, t, true)
	awaitUserHelp(t, ctx, "the session's new model on the phone", func() bool { return self.offers(t)["claude"].Name == session.model })
	before := self.offered(ctx, t, scope7Launch...)

	const refresh, stale = 30 * time.Minute, 75 * time.Minute
	self.pass(refresh)
	var after map[string]scope7Offer
	awaitUserHelp(t, ctx, "the half hour's new offers", func() bool {
		after = self.offers(t)
		for _, binary := range scope7Launch {
			if after[binary].UpdatedMs < before[binary].UpdatedMs+refresh.Milliseconds() {
				return false
			}
		}
		return true
	})
	for _, binary := range scope7Launch {
		if after[binary].Id != before[binary].Id || after[binary].Closed {
			t.Fatalf("writing %s's offer again changed what Dana may agree to: %+v, then %+v", binary, before[binary], after[binary])
		}
	}

	// the laptop sleeps: only the phone's time goes on
	rows := func(want string) bool {
		shown := userFlHarnessRows(self.dana.picker(t, false))
		return len(shown) == len(scope7Launch) && !slices.ContainsFunc(slices.Collect(maps.Values(shown)), func(grey string) bool { return grey != want })
	}
	self.phoneClock.advance(stale - 5*time.Minute)
	if !rows("") {
		t.Fatalf("the picker greys a session within 75 minutes: %v", userFlHarnessRows(self.dana.picker(t, false)))
	}
	self.phoneClock.advance(5 * time.Minute)
	if !rows("Session closed") {
		t.Fatalf("the picker shows a session 75 minutes after its laptop's last word: %v", userFlHarnessRows(self.dana.picker(t, false)))
	}
	for binary, offer := range self.offers(t) {
		if !offer.Closed || offer.UpdatedMs != after[binary].UpdatedMs {
			t.Fatalf("%s's offer reads %+v after the laptop slept", binary, offer)
		}
	}
	ended := self.dana.cli.converse(ctx, nil, userFlRunArgs("sonnet 5", "Name the slow pages.")...)
	if ended.err == nil || !strings.Contains(ended.output, scope7NoSession) {
		t.Fatalf("the phone sent a run to a sleeping laptop: %v\n%s", ended.err, ended.output)
	}
	self.closing.Screens().Showed("the phone", "ur run to a sleeping laptop", ended.output)

	// it wakes, and its offers are there again
	self.laptopClock.advance(stale)
	awaitUserHelp(t, ctx, "the woken laptop's sessions", func() bool { return rows("") })
	self.offered(ctx, t, scope7Launch...)
}
