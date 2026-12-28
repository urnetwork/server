//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Acme, the team of OVR-3 to OVR-5: each person's own laptop, a phone where the case needs one, and a tagged runner.
// A person's screen on the providers' questions is their desktop app over its daemon, or their phone's app over the
// core in its own process.
package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// Who is in the team beside Ana, its Owner, and which of them carry a phone.
type userOvrTeamSettings struct {
	// Ben is an Admin and Dee a Network admin.
	Admins bool
	// Finn is another Member, on one device.
	Bystander bool
	// Cleo has a phone too.
	MemberPhone bool
	// The tag of a runner no person sits at, empty for none.
	RunnerTag string
}

// One person of the team.
type userOvrPerson struct {
	*userOvrDesk
	member *WorldTeamMember
	// nil for a person without one
	phone *userOvrPhone
}

// A person's phone, whose app holds the device's core itself.
type userOvrPhone struct {
	*userOvrScreen
	caller *directComputeCaller
}

// The team on the case's world.
type userOvrTeam struct {
	*WorldTeam
	world     *userOvrWorld
	networkId sidecar.Id
	// ben and dee are nil where the case has no other admins
	ana, ben, dee, cleo *userOvrPerson
	// nil where the case has none
	finn, runner *sidecart3.T3Device
}

// Someone who joined, before their screens are open.
type userOvrJoined struct {
	member  *WorldTeamMember
	devices []*sidecart3.T3Device
}

// Makes the team with its people, its credit and its first policy, and opens everyone's screens.
func (self *userOvrWorld) openTeam(ctx context.Context, name string, args *userOvrTeamSettings) *userOvrTeam {
	t := self.t
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = name, 2, nil
	if args.RunnerTag != "" {
		settings.Tags = []string{args.RunnerTag}
	}
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = self.configureDirectDevice
	made, err := self.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	owner := made.Owner.Devices()[0]
	team := &userOvrTeam{WorldTeam: made, world: self, networkId: owner.Sidecar().Identity().NetworkId}
	ana := &userOvrJoined{member: made.Owner, devices: made.Owner.Devices()}
	count := 1
	if args.MemberPhone {
		count = 2
	}
	cleo := team.join(ctx, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, count)
	joined := []*userOvrJoined{ana, cleo}
	var ben, dee, finn *userOvrJoined
	if args.Admins {
		ben = team.join(ctx, "ben", bridge.MemberRole_MEMBER_ROLE_ADMIN, 1)
		dee = team.join(ctx, "dee", bridge.MemberRole_MEMBER_ROLE_NETWORK_ADMIN, 1)
		joined = append(joined, ben, dee)
		if _, err := team.FileStatement(ctx, owner, bridge.SignedType_SIGNED_ADMIN_SET, &protocol.AdminSet{
			Owners: [][]byte{made.Owner.MemberId.Bytes()}, Admins: [][]byte{ben.member.MemberId.Bytes()},
			NetworkAdmins: [][]byte{dee.member.MemberId.Bytes()}, Threshold: 1,
		}); err != nil {
			t.Fatalf("Ana signs who administers the team: %v", err)
		}
		if err := team.AwaitServerRole(ctx, ben.member, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, dee.member, model.NetworkMemberRoleNetworkAdmin); err != nil {
			t.Fatal(err)
		}
	}
	if args.Bystander {
		finn = team.join(ctx, "finn", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		joined = append(joined, finn)
		team.finn = finn.devices[0]
	}
	if args.RunnerTag != "" {
		tagId, _ := team.TagId(args.RunnerTag)
		runners, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: "runner", Count: 1, Root: made.Owner.Root,
			Tags: []string{hex.EncodeToString(tagId.Bytes())}, Settings: self.configureDirectDevice})
		if err == nil {
			err = team.AdmitTaggedDevices(ctx, owner, args.RunnerTag, runners)
		}
		if err != nil {
			t.Fatalf("add the team's runner: %v", err)
		}
		team.runner = runners[0]
	}
	team.saveCompute(ctx, owner, cleo.member)
	self.paidLot(ctx, team.networkId, self.settings.FundingNanoUsd)
	self.ledger.allowNetwork(team.networkId)
	if self.payer != nil {
		self.acceptSearchTerms(ctx, owner)
	}
	for _, person := range joined {
		team.keepVault(ctx, person)
	}
	team.ana, team.cleo = team.sit(ctx, "Ana", ana), team.sit(ctx, "Cleo", cleo)
	if args.Admins {
		team.ben, team.dee = team.sit(ctx, "Ben", ben), team.sit(ctx, "Dee", dee)
	}
	for _, device := range []*sidecart3.T3Device{team.finn, team.runner} {
		if device != nil {
			self.awaitCaller(ctx, device)
		}
	}
	return team
}

// Brings a person into the team as an invite does, with count devices of their own.
func (self *userOvrTeam) join(ctx context.Context, name string, role bridge.MemberRole, count int) *userOvrJoined {
	t := self.world.t
	t.Helper()
	admin := self.Owner.Devices()[0]
	person, err := self.world.NewPerson(ctx, name+"-acme")
	if err != nil {
		t.Fatal(err)
	}
	invite, err := self.Invite(ctx, self.Owner, admin, person.Email, role)
	if err != nil {
		t.Fatal(err)
	}
	member, err := self.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.AdmitMember(ctx, admin, member); err != nil {
		t.Fatal(err)
	}
	devices, err := self.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: name, Count: count, Root: member.Root, MemberId: member.MemberId,
		Settings: self.world.configureDirectDevice})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatal(err)
	}
	return &userOvrJoined{member: member, devices: devices}
}

// Ana saves the team's first policy: who searches, any provider, and a group that names Cleo, whose agents her admins
// then see by her name.
func (self *userOvrTeam) saveCompute(ctx context.Context, device *sidecart3.T3Device, cleo *WorldTeamMember) {
	t := self.world.t
	t.Helper()
	owners := map[string][]string{}
	for _, tag := range self.settings.Tags {
		owners["tag:"+tag] = []string{"autogroup:admin"}
	}
	document := map[string]any{}
	if err := json.Unmarshal([]byte(userOvrAclPolicy), &document); err != nil {
		t.Fatal(err)
	}
	document["tagOwners"], document["groups"] = owners, map[string][]string{"group:builders": {cleo.Email}}
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	subjects := &sidecar.AclWriterSubjects{Members: map[string]sidecar.Id{cleo.Email: cleo.MemberId}}
	self.hearLog(ctx, device)
	pin, err := saveWorldBase(ctx, self.world.World.settings.RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		plan, err := device.Sidecar().PlanAclPolicyWithSubjects(ctx, encoded, subjects)
		if err != nil {
			return nil, err
		}
		return device.Sidecar().SaveAclPolicyWithSubjects(ctx, encoded, plan.Digest, sidecar.SidecarActConfirmed, subjects)
	})
	if err != nil {
		t.Fatalf("save the team's policy: %v", err)
	}
	if err := self.Sync(ctx, pin.GetVersion()); err != nil {
		t.Fatal(err)
	}
	self.world.awaitApiProjection(ctx, device)
}

// Keeps for the close what device holds of the team's log, whose first entries it lets go of once the policy is saved.
func (self *userOvrTeam) hearLog(ctx context.Context, device *sidecart3.T3Device) {
	self.world.t.Helper()
	if self.world.closing == nil {
		return
	}
	if err := self.world.closing.hearLog(ctx, device.Follower().Client()); err != nil {
		self.world.t.Fatalf("read the team's log: %v", err)
	}
}

// Gives a person the vault their devices keep their agents, their settings and their record in.
func (self *userOvrTeam) keepVault(ctx context.Context, person *userOvrJoined) {
	t := self.world.t
	t.Helper()
	for _, device := range person.devices {
		if _, err := device.EvsClient(); err != nil {
			t.Fatal(err)
		}
	}
	vault, err := person.devices[0].Sidecar().EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &person.member.MemberId, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("make %s's vault: %v", person.member.Name, err)
	}
	awaitWorldRepoKeys(t, ctx, self.world.World, &WorldNetwork{T3Network: self.T3Network, Clients: person.devices}, vault.RepoId())
	for _, device := range person.devices {
		prepareUserBotFileRecord(ctx, t, device.Sidecar())
	}
}

// Opens a person's laptop, and their phone where they have one.
func (self *userOvrTeam) sit(ctx context.Context, name string, joined *userOvrJoined) *userOvrPerson {
	self.world.t.Helper()
	person := &userOvrPerson{member: joined.member}
	person.userOvrDesk = self.world.openDesk(ctx, name, joined.member.MemberId, self.world.attachDirectCaller(ctx, joined.devices[0]))
	person.acknowledge(ctx)
	if 1 < len(joined.devices) {
		person.phone = self.world.openPhone(name, self.world.attachDirectCaller(ctx, joined.devices[1]))
	}
	return person
}

// Opens the app on a person's phone.
func (self *userOvrWorld) openPhone(name string, caller *directComputeCaller) *userOvrPhone {
	t := self.t
	t.Helper()
	if err := caller.InstallOnDevice(); err != nil {
		t.Fatalf("install %s's phone's direct route: %v", name, err)
	}
	if err := caller.InstallBroker(); err != nil {
		t.Fatalf("install %s's phone's broker client: %v", name, err)
	}
	core := caller.core
	screen := &userOvrScreen{t: t, name: name + "'s phone", compute: sdk.NewSidecarComputeForTest(t, core), heard: make(chan string, 64), hearTimeout: self.settings.HearTimeout}
	t.Cleanup(core.AddEventCallback(func(event sidecar.SidecarEvent) {
		if event.Kind == sidecar.SidecarEventComputeOverrun {
			select {
			case screen.heard <- event.Outcome:
			default:
			}
		}
	}))
	return &userOvrPhone{userOvrScreen: screen, caller: caller}
}

// Ends the app on a person's phone and opens it again on what the phone keeps, as its system does many times in a day.
func (self *userOvrWorld) startPhoneAgain(ctx context.Context, person *userOvrPerson) {
	t := self.t
	t.Helper()
	device := person.phone.caller.device
	if err := device.Restart(ctx); err != nil {
		t.Fatalf("start %s's phone again: %v", person.name, err)
	}
	if _, err := device.EvsClient(); err != nil {
		t.Fatal(err)
	}
	person.phone = self.openPhone(person.name, self.attachDirectCaller(ctx, device))
}

// The app on a device no person of the case sits at, which hears nothing the test asks after.
func (self *userOvrTeam) app(device *sidecart3.T3Device) *sdk.SidecarCompute {
	self.world.t.Helper()
	return sdk.NewSidecarComputeForTest(self.world.t, device.Sidecar())
}

// Every screen of everyone who may be asked or told, the admins' first.
func (self *userOvrTeam) screens() []*userOvrScreen {
	screens := []*userOvrScreen{}
	for _, person := range []*userOvrPerson{self.ana, self.ben, self.dee, self.cleo} {
		if person == nil {
			continue
		}
		screens = append(screens, person.userOvrScreen)
		if person.phone != nil {
			screens = append(screens, person.phone.userOvrScreen)
		}
	}
	return screens
}

// Charges an agent's earlier work of the day at a provider that never runs past a hold.
func (self *userOvrDesk) spend(ctx context.Context, agentId sidecar.Id, amount int64) {
	self.world.t.Helper()
	self.world.spendAgent(ctx, self.core().Identity(), self.memberId, agentId, amount)
}

// Opens one of the person's agents with left of its $5 day still to spend.
func (self *userOvrDesk) openWithLeft(ctx context.Context, name, model string, left int64, tools ...string) (sidecar.HarnessAgent, sidecar.Id) {
	self.world.t.Helper()
	agent := self.open(name, model, tools...)
	agentId := self.billed(ctx, agent)
	self.spend(ctx, agentId, 5*computeLedgerCredit-left)
	return agent, agentId
}

// SayGM serves an agent's next call with the costlier model at $2.00, which ends the run.
func (self *userOvrDesk) overrun(ctx context.Context, agent sidecar.HarnessAgent, prompt string) {
	self.world.t.Helper()
	self.overrunAt(ctx, agent, userOvrSaygmFlash, self.world.saygm, prompt)
}

// seller serves the next call of an agent on model with the costlier model at $2.00.
func (self *userOvrDesk) overrunAt(ctx context.Context, agent sidecar.HarnessAgent, model string, seller *computetest.FakeInferenceProvider, prompt string) {
	self.world.t.Helper()
	seller.Script(userOvrPast("The linker ran out of memory."))
	self.prompt(agent, prompt)
	self.dismiss(ctx, agent, self.failure(ctx, agent, model, sidecar.InferErrorModelRefused, ""))
	self.settled(ctx)
}

// Counts the wakes each device is sent.
func userOvrWakes(ctx context.Context, t testing.TB, devices ...*sidecart3.T3Device) []*pay3NoticeDevice {
	t.Helper()
	clientIds := []sidecar.Id{}
	for _, device := range devices {
		clientIds = append(clientIds, device.Sidecar().Identity().ClientId)
	}
	return userOvrClientWakes(ctx, t, clientIds...)
}

// Counts the wakes each device's client is sent.
func userOvrClientWakes(ctx context.Context, t testing.TB, clientIds ...sidecar.Id) []*pay3NoticeDevice {
	t.Helper()
	redis := model.NewSidecarPushRedis(nil)
	watches := []*pay3NoticeDevice{}
	for _, clientId := range clientIds {
		watch := &pay3NoticeDevice{id: connect.Id(clientId), redis: redis}
		watch.hintStart = watch.countHints(ctx, t)
		watches = append(watches, watch)
	}
	return watches
}

// The team's questions as the broker keeps them.
func (self *userOvrTeam) questions(ctx context.Context) []*computemodel.ComputeOverrunQuestion {
	t := self.world.t
	t.Helper()
	db, err := self.world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	questions := []*computemodel.ComputeOverrunQuestion{}
	if err := db.Tx(ctx, func(tx operator.DbTx) error {
		questions, err = computemodel.ComputeOverrunsInTx(ctx, tx, self.networkId)
		return err
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly); err != nil {
		t.Fatal(err)
	}
	return questions
}

// Asks api for the providers' questions, or answers one, with a device's own credential and no client of ours between.
func (self *userOvrTeam) callOverruns(ctx context.Context, device *sidecart3.T3Device, method string, body any) (int, string) {
	t := self.world.t
	t.Helper()
	status, answer, err := self.world.T3().Api().Call(ctx, method, "/compute/overruns", device.Bearer(), body)
	if err != nil {
		t.Fatalf("%s /compute/overruns from %s: %v", method, device.Name, err)
	}
	return status, strings.TrimSpace(string(answer))
}

// A device that may not answer is refused by api itself, at the very revision the question is at.
func (self *userOvrTeam) checkAnswerRefused(ctx context.Context, device *sidecart3.T3Device, revision int64) {
	t := self.world.t
	t.Helper()
	for _, answer := range []string{"keep", "stop", "resume"} {
		if status, body := self.callOverruns(ctx, device, http.MethodPost, map[string]any{"provider": "saygm", "answer": answer, "revision": revision}); status != http.StatusForbidden {
			t.Errorf("api answered %s's %s with %d %s", device.Name, answer, status, body)
		}
	}
	if err := self.app(device).AnswerOverrun("saygm", "keep"); err == nil {
		t.Errorf("%s's app answered the question", device.Name)
	}
}

// Every screen shows the provider's question in state, open or not, with only the network's readers told how many calls
// ran past and by how much.
func (self *userOvrTeam) checkQuestion(ctx context.Context, label, provider, state string, open bool, count, overrun int64) {
	t := self.world.t
	t.Helper()
	for _, screen := range self.screens() {
		view, status := screen.overruns(ctx, provider)
		if status.State != state || status.Open != open || status.Count != count || status.OverrunNanoUsd != overrun {
			t.Errorf("%s: %s shows %s as %+v, want %s, open %t, %d calls %s past", label, screen.name, provider, status, state, open, count, sidecar.ComputeMoneyText(overrun))
		}
		member := slices.Contains(self.cleo.screens(), screen)
		if view.CanAnswer == member {
			t.Errorf("%s: %s may answer: %t", label, screen.name, view.CanAnswer)
		}
	}
}

// The person's own screens.
func (self *userOvrPerson) screens() []*userOvrScreen {
	screens := []*userOvrScreen{self.userOvrScreen}
	if self.phone != nil {
		screens = append(screens, self.phone.userOvrScreen)
	}
	return screens
}

// Runs ur at the person's own terminal, which refuses it without asking anything.
func (self *userOvrDesk) refusedAtTerminal(ctx context.Context, words string, args ...string) {
	t := self.world.t
	t.Helper()
	terminal := (&parStack{}).followTerminal(t, self.terminal.command(ctx, self.terminal.executable, args...))
	shown := terminal.await(ctx, t, words)
	if strings.Contains(shown, "[y/N]") {
		t.Errorf("ur %s asked %s before it refused:\n%s", strings.Join(args, " "), self.name, shown)
	}
	terminal.fails(ctx, t)
}

// The person's devices, their laptop first.
func (self *userOvrPerson) devices() []*sidecart3.T3Device {
	devices := []*sidecart3.T3Device{self.caller.device}
	if self.phone != nil {
		devices = append(devices, self.phone.caller.device)
	}
	return devices
}

// The team's one question, about SayGM, after count overruns.
func (self *userOvrTeam) question(ctx context.Context, count int64, open bool) *computemodel.ComputeOverrunQuestion {
	t := self.world.t
	t.Helper()
	questions := self.questions(ctx)
	if len(questions) != 1 || questions[0].Provider != 3 || questions[0].OverrunCount != count || questions[0].Open() != open {
		for _, question := range questions {
			t.Logf("the team is asked %+v", *question)
		}
		t.Fatalf("the team has %d questions, want one of SayGM after %d overruns, open %t", len(questions), count, open)
	}
	return questions[0]
}

// The team's question about one provider, of several.
func (self *userOvrTeam) questionOf(ctx context.Context, provider computeservice.ComputeProviderCode) *computemodel.ComputeOverrunQuestion {
	t := self.world.t
	t.Helper()
	questions := self.questions(ctx)
	index := slices.IndexFunc(questions, func(question *computemodel.ComputeOverrunQuestion) bool { return question.Provider == int16(provider) })
	if index < 0 {
		t.Fatalf("the team has no question about provider %d", provider)
	}
	return questions[index]
}

// The app lists want alone, as the call of the agent this person knows by name.
func (self *userOvrScreen) checkOverrun(ctx context.Context, want *sidecar.ComputeOverrunItem, name string) {
	t := self.t
	t.Helper()
	view, _ := self.overruns(ctx, want.ProviderSlug)
	if len(view.Overruns) != 1 {
		t.Errorf("%s lists %d overruns, want one", self.name, len(view.Overruns))
		return
	}
	got := *view.Overruns[0]
	if got.AgentName == nil || got.AgentName.Text != name || got.AgentName.Trust != sidecar.ComputeNamePlain {
		t.Errorf("%s names the agent %+v, want %s", self.name, got.AgentName, name)
	}
	if got.AgentId == nil || *got.AgentId != *want.AgentId || got.MemberId == nil || *got.MemberId != *want.MemberId {
		t.Errorf("%s reads another agent's overrun: %+v", self.name, got)
	}
	got.ChargeId, got.SettleTimeMs, got.AgentName, got.AgentId, got.MemberId = sidecar.Id{}, 0, nil, want.AgentId, want.MemberId
	if got != *want {
		t.Errorf("%s reads the overrun %+v, want %+v", self.name, got, *want)
	}
}

// Opens a window of ur harness on the laptop, with a local agent in it, on the question that waits under Needs you.
func (self *userOvrDesk) console(ctx context.Context, agent string) *userPar12Console {
	t := self.world.t
	t.Helper()
	console := openUserPar12Console(ctx, t, agent, self.terminal.command(ctx, self.terminal.executable, "harness", "--agent", agent, "--model", "local-par-off"))
	console.await(ctx, t, "the question under Needs you", func(screen *userPar12Screen) bool { return screen.holds("[Needs you 1]") })
	console.open(ctx, t, "Needs you")
	return console
}

// Whether the screen holds text, which it may break across its rows.
func userOvrShows(screen *userPar12Screen, text string) bool {
	shown := strings.Builder{}
	for _, row := range slices.Sorted(maps.Keys(screen.rows)) {
		shown.WriteString(screen.rows[row])
	}
	bare := func(text string) string { return strings.Join(strings.Fields(text), "") }
	return strings.Contains(bare(shown.String()), bare(text))
}

// Runs ur twice under a process Claude Code runs in on the person's laptop, at a terminal, to read the question and to
// answer it. Each is refused, and neither shows the question.
func (self *userOvrDesk) refusedUnderClaude(ctx context.Context) {
	t := self.world.t
	t.Helper()
	runs, err := self.core().Runs()
	if err != nil {
		t.Fatal(err)
	}
	// the shell waits until the run store knows its process as Claude Code's
	const script = `read go; "$0" compute providers; echo "claude-read $?"; "$0" compute providers keep saygm; echo "claude-kept $?"; exit 3`
	command := exec.CommandContext(ctx, "sh", "-c", script, self.terminal.executable)
	command.Dir, command.Env = self.terminal.home, self.terminal.env
	terminal := (&parStack{}).followTerminal(t, command)
	process, err := sidecar.SystemProcessTable().Process(command.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: sidecar.NewId(), Harness: "claude", ProcessId: process.Identity.Pid,
		ProcessStartMillis: process.Identity.StartMillis}); err != nil {
		t.Fatal(err)
	}
	terminal.send(t, "")
	shown := terminal.await(ctx, t, "claude-read ") + terminal.await(ctx, t, "claude-kept ")
	terminal.fails(ctx, t)
	if strings.Contains(shown, "SayGM") || strings.Contains(shown, "[y/N]") || strings.Count(shown, "refresh model providers") != 2 {
		t.Errorf("under Claude Code on %s's laptop ur showed:\n%s", self.name, shown)
	}
}
