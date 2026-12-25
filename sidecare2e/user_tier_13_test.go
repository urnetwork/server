//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-13: one balance for a Team, each member under a budget of their own.

package sidecare2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const (
	tier13Funding = 3 * computeLedgerCredit
	// What each member's agent spends on its longer work, which leaves less than one more call holds
	tier13LongWork = (tier13Funding - 2*directFixtureCharge - directFixtureHold/2) / 2
	tier13Prompt   = "Compare the two harbour drafts for the spring programme."
)

// One person of the Team, on one device with their app.
type tier13Person struct {
	*tierApp
	member *WorldTeamMember
}

// Enrolls person's one device on the Team at role, with the app on it.
func newTier13Person(ctx context.Context, world *directComputeWorld, stripe *computeLedgerStripeFixture, team *WorldTeam, name string, role bridge.MemberRole) *tier13Person {
	t := world.t
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()[0]
	invite, err := team.Invite(ctx, team.Owner, owner, person.Email, role)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Name: name, Count: 1, Root: member.Root, MemberId: member.MemberId,
		Settings: func(name string, settings *sidecar.SidecarSettings) {
			world.configureDirectDevice(name, settings)
			stripe.configureStripeBuyer(name, settings)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatal(err)
	}
	world.awaitApiProjection(ctx, devices[0])
	return &tier13Person{member: member, tierApp: openTierApp(ctx, t, devices[0], nil)}
}

// Gives the person's agents the remote model: their own vault, which keeps the disclosure they read, and the router.
func (self *tier13Person) remoteModel(ctx context.Context, world *directComputeWorld) *directComputeCaller {
	self.t.Helper()
	evs, err := self.device.EvsClient()
	if err != nil {
		self.t.Fatal(err)
	}
	vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &self.member.MemberId, Confirmed: true,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, self.device, vault.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
		self.t.Fatal(err)
	}
	record, err := self.device.Sidecar().Record()
	if err == nil {
		err = record.BindMemberReplica(self.device.Follower().Client(), evs)
	}
	if err != nil {
		self.t.Fatal(err)
	}
	caller := world.attachDirectCaller(ctx, self.device)
	if err := caller.InstallOnDevice(); err != nil {
		self.t.Fatal(err)
	}
	if err := caller.acknowledge(ctx); err != nil {
		self.t.Fatalf("%s reads the model's disclosure: %v", self.member.Name, err)
	}
	return caller
}

// The requests in the person's Needs you, and the whole answer they came in.
func (self *tier13Person) needsYou() ([]*sidecar.ComputePlanRequest, string) {
	self.t.Helper()
	word, err := self.Compute().Tiers()
	plans := &sidecar.ComputeTiers{}
	if err != nil || json.Unmarshal([]byte(word), plans) != nil {
		self.t.Fatalf("%s's Needs you: %s, %v", self.member.Name, word, err)
	}
	return plans.Requests, word
}

// How many content-free compute hints the server has pushed to the person's device.
func (self *tier13Person) computeHints(ctx context.Context) int {
	self.t.Helper()
	device := &pay3NoticeDevice{id: connect.Id(self.device.Sidecar().Identity().ClientId), redis: model.NewSidecarPushRedis(nil)}
	return device.countHints(ctx, self.t)
}

// One balance pays for every member of a Team, each call under its member's budget. When it runs out, a member who may
// not buy asks, the request reaches the Owner and the Billing admin, and either's purchase answers it for everyone.
func TestE2eUserTier13(t *testing.T) {
	run := readTierRun(t, "TIER-13")
	closing := newPayStripeClose(t, "TIER-13")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, stripe *computeLedgerStripeFixture) {
		runTier13(ctx, stripe, run, closing)
		run.completed = true
	})
	run.reportChild(t, childOutput, ranChild)
}

// See the file's comment.
func runTier13(ctx context.Context, stripe *computeLedgerStripeFixture, run *tierRun, closing *caseClose) {
	t := stripe.t
	t.Helper()
	world := newDirectComputeWorld(t, ctx, stripe.computeLedgerWorld)
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "acme-tier-13", 1, nil
	teamSettings.OwnerDeviceSettings = func(name string, settings *sidecar.SidecarSettings) {
		world.configureDirectDevice(name, settings)
	}
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, teamSettings)
	if err != nil {
		t.Fatal(err)
	}
	networkId := sidecar.Id(team.NetworkId)
	world.ledger.allowNetwork(networkId)
	computeledger.RegisterComputeSpendableService("acme-tier-13", computeLedgerStripeBuyer{networkId: networkId})
	anaDevice := team.Owner.Devices()[0]
	world.awaitApiProjection(ctx, anaDevice)
	ana := &tier13Person{member: team.Owner, tierApp: openTierApp(ctx, t, anaDevice, nil)}
	dee := newTier13Person(ctx, world, stripe, team, "dee-tier-13", bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN)
	cleo := newTier13Person(ctx, world, stripe, team, "cleo-tier-13", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	ben := newTier13Person(ctx, world, stripe, team, "ben-tier-13", bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if _, err := team.SetAdmins(ctx, anaDevice, []*WorldTeamMember{ben.member}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ben.member, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	for _, device := range []*sidecart3.T3Device{anaDevice, dee.device, cleo.device, ben.device} {
		world.awaitApiProjection(ctx, device)
	}
	for _, person := range []*tier13Person{ana, dee, cleo, ben} {
		if may := person.tiers().MayBuy; may != (person == ana || person == dee) {
			t.Fatalf("%s may buy: %t", person.member.Name, may)
		}
	}
	world.paidLot(ctx, networkId, tier13Funding)

	// (1) Cleo's and Ben's agents work from the one balance. Ben's own budget stops his next call, which opens no
	// sheet, while the balance still pays for Cleo.
	needed := make(chan string, 16)
	defer cleo.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		if event.Kind == string(sidecar.SidecarEventComputeNeeded) {
			needed <- event.Outcome
		}
	})).Close()
	agents := map[*tier13Person]*directComputeCaller{cleo: cleo.remoteModel(ctx, world), ben: ben.remoteModel(ctx, world)}
	spent := int64(0)
	ask := func(person *tier13Person, count int) {
		t.Helper()
		world.provider.Script(directFixtureTurn())
		request := directFixtureRequest()
		request.Messages[0].Parts[0].Text = tier13Prompt
		if answer := callDirect(ctx, agents[person], request); answer.err != nil || answer.text != directFixtureAnswer {
			t.Fatalf("%s's agent asked the remote model: %+v", person.member.Name, answer)
		}
		call := world.keptDirectCall(agents[person], count)
		world.settleReceipt(ctx, call)
		world.checkDirectSettlement(ctx, agents[person], call, directFixtureCharge, 0, 1)
		spent += directFixtureCharge
		if balance := cleo.balance(); balance.AvailableNanoUsd != tier13Funding-spent {
			t.Fatalf("after %s's call the balance is %d, want %d for everyone", person.member.Name, balance.AvailableNanoUsd, tier13Funding-spent)
		}
	}
	ask(cleo, 1)
	world.ledger.setBudget(networkId, &computemodel.ComputeBudgetLine{
		SubjectId: ben.member.MemberId, Budget: "member", Period: computemodel.ComputeBudgetPeriodDay,
		// a reservation shrinks to the budget's room, down to the call's own hold, so a second call lacks one nano-USD
		CapNanoUsd: directFixtureCharge + directFixtureHold - 1,
	})
	ask(ben, 1)
	requireDirectInferError(t, callDirect(ctx, agents[ben], directFixtureRequest()).err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBudget)
	if upsell := ben.upsell(&sidecar.ComputeAction{Action: sidecar.ComputeActionModel, Reason: sidecar.InferQuotaReasonBudget}); upsell.Sheet != "" {
		t.Fatalf("Ben's budget opened the %q sheet", upsell.Sheet)
	}
	world.ledger.clearBudgets(networkId)
	run.checkpointBroker(ctx, world, 0, 2, cleo.device, ben.device)
	for _, person := range []*tier13Person{cleo, ben} {
		world.settleInference(ctx, person.device, tier13LongWork)
		world.book(ctx, networkId, 1)
		spent += tier13LongWork
	}
	spend := &sidecar.ComputeSpendView{}
	word, err := ana.Compute().Spend(`{"by":"member"}`)
	if err != nil || json.Unmarshal([]byte(word), spend) != nil || len(spend.Lines) != 1 || spend.Lines[0].Total.AmountNanoUsd != spent {
		t.Fatalf("Ana's spend view: %s, %v, want %d in one line", word, err, spent)
	}
	byMember := map[sidecar.Id]int64{}
	for _, row := range spend.Lines[0].Rows {
		if row.Row == nil || row.Row.MemberId == nil {
			t.Fatalf("Ana's spend view has a call of no member: %s", word)
		}
		byMember[*row.Row.MemberId] += row.Row.Total.AmountNanoUsd
	}
	if each := directFixtureCharge + int64(tier13LongWork); len(byMember) != 2 || byMember[cleo.member.MemberId] != each || byMember[ben.member.MemberId] != each {
		t.Fatalf("Ana's spend view splits it %v, want %d each for Cleo and Ben", byMember, each)
	}

	// (2) the balance can't cover Cleo's next call, which opens Ask your admin and no purchase, and she sends it
	calls := len(world.provider.Calls())
	request := directFixtureRequest()
	request.Messages[0].Parts[0].Text = tier13Prompt
	requireDirectInferError(t, callDirect(ctx, agents[cleo], request).err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBalance)
	select {
	case action := <-needed:
		if action != sidecar.ComputeActionModel {
			t.Fatalf("Cleo's refusal raised compute_needed for %q", action)
		}
	case <-ctx.Done():
		t.Fatalf("Cleo's refusal raised no compute_needed: %v", ctx.Err())
	}
	refused := &sidecar.ComputeAction{Action: sidecar.ComputeActionModel, Reason: sidecar.InferQuotaReasonBalance, CanBuyCredits: true, CanLink: true}
	if upsell := cleo.upsell(refused); upsell.Sheet != "request" || upsell.Plan != "pro" || upsell.RaiseCap {
		t.Fatalf("Cleo's app opened %+v, want Ask your admin for Compute Pro and no purchase", upsell)
	}
	if address, err := cleo.Compute().Subscribe("pro"); err == nil || address != "" {
		t.Fatalf("Cleo, who may not buy, got a checkout page: %q, %v", address, err)
	}
	hints := map[*tier13Person]int{ana: ana.computeHints(ctx), dee: dee.computeHints(ctx)}
	if err := cleo.Compute().Request(sidecar.ComputeActionModel); err != nil {
		t.Fatalf("Cleo asks her admin: %v", err)
	}
	for _, admin := range []*tier13Person{ana, dee} {
		if count := admin.computeHints(ctx); count <= hints[admin] {
			t.Fatalf("%s's device was not pushed a hint of Cleo's request: %d before it and %d after", admin.member.Name, hints[admin], count)
		}
		requests, word := admin.needsYou()
		if len(requests) != 1 || requests[0].MemberId != cleo.member.MemberId.String() || requests[0].Action != sidecar.ComputeActionModel ||
			requests[0].Plan != "pro" || requests[0].RequestedMs <= 0 {
			t.Fatalf("%s's Needs you shows %+v, want Cleo's request for Compute Pro", admin.member.Name, requests)
		}
		if strings.Contains(word, tier13Prompt) || strings.Contains(word, directFixtureModel) {
			t.Fatalf("%s's Needs you carries Cleo's work", admin.member.Name)
		}
	}
	for _, person := range []*tier13Person{ben, cleo} {
		if requests, _ := person.needsYou(); len(requests) != 0 {
			t.Fatalf("%s, who may not buy, was sent %+v", person.member.Name, requests)
		}
	}
	run.checkpointBroker(ctx, world, 1, 2, cleo.device, ben.device)

	// (3) dee takes Compute Pro from Needs you, which answers the request for everyone
	if upsell := dee.upsell(refused); upsell.Sheet != "tiers" || upsell.Plan != "pro" {
		t.Fatalf("dee's app opened %+v, want the plan sheet with Compute Pro chosen", upsell)
	}
	before := cleo.balance().AvailableNanoUsd
	pro := tierPlan(t, dee.tiers(), "pro")
	dee.subscribe(ctx, stripe, "pro")
	for _, person := range []*tier13Person{ana, dee, cleo, ben} {
		plans := person.tiers()
		if plans.Period == nil || plans.Period.Tier != "pro" || plans.Period.State != "active" || len(plans.Requests) != 0 {
			t.Fatalf("after dee's purchase %s sees %+v with %d requests, want Compute Pro and none", person.member.Name, plans.Period, len(plans.Requests))
		}
	}
	if balance := cleo.balance(); balance.AvailableNanoUsd != before+pro.GrantNanoUsd || pro.GrantNanoUsd < 15*computeLedgerCredit {
		t.Fatalf("Compute Pro left the Team %d of %d, want its grant, %d, once", balance.AvailableNanoUsd, before, pro.GrantNanoUsd)
	}
	if got := len(world.provider.Calls()); got != calls {
		t.Fatalf("%d refused calls reached the provider", got-calls)
	}
	world.provider.Script(directFixtureTurn())
	if answer := callDirect(ctx, agents[cleo], request); answer.err != nil || answer.text != directFixtureAnswer {
		t.Fatalf("Cleo's call after the purchase: %+v", answer)
	}
	last := world.keptDirectCall(agents[cleo], 2)
	world.checkDirectPrivacy(tier13Prompt, last)

	// one balance paid for both members' calls, the refused ones left no charge, and the Team's log holds who came in
	world.settleReceipt(ctx, last)
	world.checkDirectSettlement(ctx, agents[cleo], last, directFixtureCharge, 0, 1)
	spent += directFixtureCharge
	closing.plantPayWords(tier13Prompt, directFixtureAnswer)
	note := closing.tierNote(ctx, t, team.WorldNetwork)
	closing.expectWallets(ctx, t, &payWallet{
		network: team.WorldNetwork, credited: tier13Funding + pro.GrantNanoUsd,
		kindSpent: map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: spent},
		files:     []*caseRepoFile{note},
		statements: []string{"repo_create(directory)", "member_admit", "sidecar_admit", "member_admit", "sidecar_admit", "member_admit", "sidecar_admit",
			"admin_set", "repo_create", "repo_grant"},
	})
	closing.finish(ctx, t)
}

// Leaves the network with the world's own budgets.
func (self *directFixtureLedger) clearBudgets(networkId sidecar.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.budgetLines, networkId)
}
