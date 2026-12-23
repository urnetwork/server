//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What OVR-6 to OVR-10 add to the overruns' world: calls past a budget by any amount at either seller, the rows the
// broker keeps of them, networks of one person, and a company with someone in every role.
package sidecare2e

import (
	"context"
	"encoding/json"
	"maps"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const (
	// What an agent has left of its day when a call of its runs past it.
	userOvrLeft = 5 * userOvrCent
	// How far past it userOvrPast's $2.00 runs.
	userOvrPastBudget = userOvrPastCharge - userOvrLeft
	// What the sellers answer a call that runs past, which the services never read.
	userOvrPastAnswer = "The linker ran out of memory."
	// What an agent whose call runs past was asked.
	userOvrPastPrompt = "Summarize the failing build."
)

// An agent of the person's with $0.05 of its day left makes one call, which seller answers with turn. Another model
// served it, so its run ends.
func (self *userOvrPerson) runPast(ctx context.Context, name, model string, seller *computetest.FakeInferenceProvider, turn *computetest.FakeInferenceTurn) (sidecar.HarnessAgent, sidecar.Id) {
	self.world.t.Helper()
	agent, agentId := self.openWithLeft(ctx, name, model, userOvrLeft)
	self.runEnded(ctx, agent, model, seller, turn)
	return agent, agentId
}

// The agent's next call is answered with turn by another model than the one it declared, which ends its run.
func (self *userOvrPerson) runEnded(ctx context.Context, agent sidecar.HarnessAgent, model string, seller *computetest.FakeInferenceProvider, turn *computetest.FakeInferenceTurn) {
	self.world.t.Helper()
	seller.Script(turn)
	self.prompt(agent, userOvrPastPrompt)
	self.dismiss(ctx, agent, self.failure(ctx, agent, model, sidecar.InferErrorModelRefused, ""))
	self.settled(ctx)
}

// The agent's next call is served as declared.
func (self *userOvrPerson) runServed(ctx context.Context, agent sidecar.HarnessAgent, model string, seller *computetest.FakeInferenceProvider, turn *computetest.FakeInferenceTurn) {
	self.world.t.Helper()
	seller.Script(turn)
	self.prompt(agent, userOvrPastPrompt)
	self.answered(ctx, agent, strings.Join(turn.Deltas, ""), model)
	self.settled(ctx)
}

// Enrolls a network of one person and one laptop, who agreed to both sellers.
func (self *userOvrWorld) openAlone(ctx context.Context, name string) *userOvrPerson {
	self.t.Helper()
	caller := self.addCallersWithFunding(ctx, name, 1, self.settings.FundingNanoUsd)[0]
	prepareUserBotFileRecord(ctx, self.t, caller.device.Sidecar())
	person := &userOvrPerson{userOvrDesk: self.openDesk(ctx, name, caller.device.MemberId, caller)}
	person.acknowledge(ctx)
	return person
}

// The person's network.
func (self *userOvrPerson) networkId() sidecar.Id { return self.core().Identity().NetworkId }

// Counts the compute_overrun events each device raises, by its name, from its first start on. An app shows each as one
// notification.
type userOvrNoticeCounts struct {
	stateLock    sync.Mutex
	deviceCounts map[string]int
}

// See T3SidecarSettings.EventTee.
func (self *userOvrNoticeCounts) hear(name string, event sidecar.SidecarEvent) {
	if event.Kind != sidecar.SidecarEventComputeOverrun {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.deviceCounts[name]++
}

// How many device has raised.
func (self *userOvrNoticeCounts) of(device *sidecart3.T3Device) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.deviceCounts[device.Name]
}

// The providers' states a view gives, without what each device works out for itself: who may move where.
func userOvrStates(view *sidecar.ComputeOverrunsView) []sidecar.ComputeProviderStatus {
	states := []sidecar.ComputeProviderStatus{}
	for _, status := range view.Providers {
		state := *status
		state.StopPreview = nil
		states = append(states, state)
	}
	return states
}

// The ur command, the laptop's app and the phone's give one state of the providers.
func (self *userOvrPerson) checkOneState(ctx context.Context, label string) {
	t := self.world.t
	t.Helper()
	output, err := self.ur(ctx, "compute", "providers", "--json")
	printed := userOvrDecode[sidecar.ComputeOverrunsView](t, self.name+"'s ur compute providers --json", output, err)
	answer, err := self.compute.Providers()
	shown := userOvrDecode[sidecar.ComputeOverrunsView](t, self.name+"'s app", answer, err)
	if !reflect.DeepEqual(printed, shown) {
		t.Errorf("%s: ur prints %s and the app shows %s", label, output, answer)
	}
	if self.phone == nil {
		return
	}
	answer, err = self.phone.compute.Providers()
	if held := userOvrDecode[sidecar.ComputeOverrunsView](t, self.phone.name, answer, err); !reflect.DeepEqual(userOvrStates(held), userOvrStates(printed)) {
		t.Errorf("%s: ur prints %s and the phone shows %s", label, output, answer)
	}
}

// The step a person takes at the prompt of ur compute providers.
func userOvrConfirm(prompt, answer string, act func(shown string)) []userPlanStep {
	return []userPlanStep{{prompt: prompt, answer: answer, act: act}}
}

// One direct call as compute_charge holds it.
type userOvrRow struct {
	chargeId, networkId, subjectRef, sidecarId sidecar.Id
	memberId, agentId                          *sidecar.Id
	provider                                   int16
	catalogId, declaredId, bindingBudget       string
	amount, overrun                            int64
	settleTime                                 time.Time
}

// The booked direct calls of the networks at the two sellers, the earliest first. What was settled is booked first.
func (self *userOvrWorld) directRows(ctx context.Context, networkIds ...sidecar.Id) []*userOvrRow {
	t := self.t
	t.Helper()
	self.bookNetworks(ctx, networkIds...)
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	var rows []*userOvrRow
	if err := db.Tx(ctx, func(tx operator.DbTx) error {
		rows = nil
		for _, networkId := range networkIds {
			result, err := tx.Query(ctx, `
				SELECT charge_id, network_id, subject_ref, sidecar_id, member_id, agent_id, provider, coalesce(catalog_id, ''),
				       coalesce(declared_id, ''), coalesce(binding_budget, ''), amount_nano_usd, overrun_nano_usd, settle_time
				FROM compute_charge
				WHERE network_id = $1 AND kind = $2 AND provider IN (2, 3)
				ORDER BY settle_time, charge_id`, networkId, int16(computemodel.ComputeChargeKindInference))
			if err != nil {
				return err
			}
			for result.Next() {
				row := &userOvrRow{}
				if err := result.Scan(&row.chargeId, &row.networkId, &row.subjectRef, &row.sidecarId, &row.memberId, &row.agentId, &row.provider, &row.catalogId,
					&row.declaredId, &row.bindingBudget, &row.amount, &row.overrun, &row.settleTime); err != nil {
					result.Close()
					return err
				}
				rows = append(rows, row)
			}
			result.Close()
			if err := result.Err(); err != nil {
				return err
			}
		}
		return nil
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly); err != nil {
		t.Fatalf("read the direct charges: %v", err)
	}
	return rows
}

// Every id the rows hold.
func userOvrRowIds(rows []*userOvrRow) []sidecar.Id {
	ids := []sidecar.Id{}
	for _, row := range rows {
		ids = append(ids, row.chargeId, row.networkId, row.subjectRef, row.sidecarId)
		for _, id := range []*sidecar.Id{row.memberId, row.agentId} {
			if id != nil {
				ids = append(ids, *id)
			}
		}
	}
	return ids
}

// The questions of one network as the broker keeps them.
func (self *userOvrWorld) questionsOf(ctx context.Context, networkId sidecar.Id) []*computemodel.ComputeOverrunQuestion {
	self.t.Helper()
	return (&userOvrTeam{world: self, networkId: networkId}).questions(ctx)
}

// Someone of the company, and what their role reads.
type userOvrRole struct {
	*userOvrPerson
	role bridge.MemberRole
	// Sees every charge of the network (§9.10), and decides on a provider.
	readsAll, answers bool
}

// Acme with someone in every role beside Ana, its Owner, and Cleo: Ben an Admin, Fay a Billing admin, Gil an Auditor,
// Dee another Member, Ivy an IT admin and Noa a Network admin.
func (self *userOvrTeam) openRoles(ctx context.Context) []*userOvrRole {
	t := self.world.t
	t.Helper()
	owner := self.Owner.Devices()[0]
	people := []*struct {
		name              string
		role              bridge.MemberRole
		serverRole        model.NetworkMemberRole
		readsAll, answers bool
		joined            *userOvrJoined
	}{
		{name: "Ben", role: bridge.MemberRole_MEMBER_ROLE_ADMIN, serverRole: model.NetworkMemberRoleAdmin, readsAll: true, answers: true},
		{name: "Fay", role: bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, serverRole: model.NetworkMemberRoleBillingAdmin, readsAll: true},
		{name: "Gil", role: bridge.MemberRole_MEMBER_ROLE_AUDITOR, serverRole: model.NetworkMemberRoleAuditor, readsAll: true},
		{name: "Dee", role: bridge.MemberRole_MEMBER_ROLE_MEMBER, serverRole: model.NetworkMemberRoleMember},
		{name: "Ivy", role: bridge.MemberRole_MEMBER_ROLE_IT_ADMIN, serverRole: model.NetworkMemberRoleItAdmin, readsAll: true},
		{name: "Noa", role: bridge.MemberRole_MEMBER_ROLE_NETWORK_ADMIN, serverRole: model.NetworkMemberRoleNetworkAdmin, readsAll: true, answers: true},
	}
	admins := &protocol.AdminSet{Owners: [][]byte{self.Owner.MemberId.Bytes()}, Threshold: 1}
	for _, person := range people {
		person.joined = self.join(ctx, strings.ToLower(person.name), person.role, 1)
		memberId := person.joined.member.MemberId.Bytes()
		switch person.role {
		case bridge.MemberRole_MEMBER_ROLE_ADMIN:
			admins.Admins = append(admins.Admins, memberId)
		case bridge.MemberRole_MEMBER_ROLE_IT_ADMIN:
			admins.ItAdmins = append(admins.ItAdmins, memberId)
		case bridge.MemberRole_MEMBER_ROLE_NETWORK_ADMIN:
			admins.NetworkAdmins = append(admins.NetworkAdmins, memberId)
		}
	}
	if _, err := self.FileStatement(ctx, owner, bridge.SignedType_SIGNED_ADMIN_SET, admins); err != nil {
		t.Fatalf("Ana signs who administers the team: %v", err)
	}
	roles := []*userOvrRole{{userOvrPerson: self.ana, role: bridge.MemberRole_MEMBER_ROLE_OWNER, readsAll: true, answers: true}}
	for _, person := range people {
		if err := self.AwaitServerRole(ctx, person.joined.member, person.serverRole); err != nil {
			t.Fatal(err)
		}
		self.keepVault(ctx, person.joined)
		roles = append(roles, &userOvrRole{userOvrPerson: self.sit(ctx, person.name, person.joined), role: person.role, readsAll: person.readsAll, answers: person.answers})
	}
	// everyone reads as the role they were signed in
	self.follow(ctx, self.ana.caller)
	self.world.awaitApiProjection(ctx, owner)
	return roles
}

// What the laptop's app lists under charges, every page of it.
func (self *userOvrDesk) charges(ctx context.Context) []*sidecar.ComputeChargeViewRow {
	t := self.world.t
	t.Helper()
	rows := []*sidecar.ComputeChargeViewRow{}
	for cursor := ""; ; {
		request, err := json.Marshal(map[string]string{"cursor": cursor})
		if err != nil {
			t.Fatal(err)
		}
		answer, err := self.compute.Charges(string(request))
		page := userOvrDecode[sidecar.ComputeChargesView](t, self.name+"'s charges", answer, err)
		rows = append(rows, page.Charges...)
		if cursor = page.NextCursor; cursor == "" {
			return rows
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
	}
}

// Nine o'clock of the day after the devices' own. A schedule that runs ahead of the devices stands still between a case's
// steps, whatever they take.
func userOvrTomorrow() time.Time {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1).Add(9 * time.Hour)
}

// What a call of userOvrPast says of itself, whose being the agent as its reader knows it.
func userOvrPastNote(whose string) string {
	return "SayGM charged $2.00: $1.95 past " + whose + " daily budget. It served deepseek-r2, not deepseek-v4.1-flash."
}

// SayGM's line counts the overruns since the answer it stands on, for those who gave it.
func (self *userOvrTeam) checkSince(ctx context.Context, count int64) {
	t := self.world.t
	t.Helper()
	for _, screen := range self.ana.screens() {
		if _, saygm := screen.overruns(ctx, "saygm"); saygm.SinceAnswer != count {
			t.Errorf("%s counts %d overruns since the answer, want %d", screen.name, saygm.SinceAnswer, count)
		}
	}
}

// Everyone's app shows SayGM in state after count overruns of userOvrPast, and only Dee's leaves out how many and how
// much. A decision is offered to those who may give one.
func (self *userOvrTeam) checkStates(ctx context.Context, roles []*userOvrRole, state string, count int64) {
	t := self.world.t
	t.Helper()
	everyone := append(slices.Clone(roles), &userOvrRole{userOvrPerson: self.cleo, role: bridge.MemberRole_MEMBER_ROLE_MEMBER, readsAll: true})
	for _, person := range everyone {
		view, saygm := person.overruns(ctx, "saygm")
		known := int64(0)
		if person.readsAll {
			known = count
		}
		if saygm.State != state || saygm.Open != (state != "kept") || saygm.Count != known || saygm.OverrunNanoUsd != known*userOvrPastBudget {
			t.Errorf("%s, %s, reads SayGM as %+v, want %s after %d overruns", person.name, person.role, saygm, state, known)
		}
		if view.CanAnswer != person.answers {
			t.Errorf("%s, %s, may answer: %t", person.name, person.role, view.CanAnswer)
		}
		if int64(len(view.Overruns)) != known {
			t.Errorf("%s, %s, is listed %d overruns, want %d", person.name, person.role, len(view.Overruns), known)
		}
	}
}

// Cleo's one overrun as each role reads it, in the app and with ur: the whole of it to those who see every charge, by
// Cleo's address in place of her agent's name, and only that the question stands to Dee.
func (self *userOvrTeam) checkRoles(ctx context.Context, roles []*userOvrRole, past *sidecar.ComputeOverrunItem, state string, count int64) {
	t := self.world.t
	t.Helper()
	self.checkStates(ctx, roles, state, count)
	whose := "agent of " + self.cleo.member.Email
	for _, person := range roles {
		if person.readsAll {
			person.checkOverrun(ctx, past, whose)
			person.checkPrints(ctx, []string{userOvrPastNote(whose + "'s")}, "compute", "charges")
			person.checkPrints(ctx, []string{"$2.00 charged for " + whose + ", $1.95 past the reservation",
				"served " + past.CatalogId + ", declared " + past.DeclaredId}, "compute", "providers")
			index := slices.IndexFunc(person.charges(ctx), func(row *sidecar.ComputeChargeViewRow) bool { return 0 < row.Charge.OverrunNanoUsd })
			if index < 0 {
				t.Errorf("%s, %s, reads no charge past a budget in the app", person.name, person.role)
			}
			continue
		}
		if rows := person.charges(ctx); len(rows) != 0 {
			t.Errorf("%s, %s, reads %d charges of others", person.name, person.role, len(rows))
		}
		for _, args := range [][]string{{"compute", "charges"}, {"compute", "providers"}} {
			shown := person.checkPrints(ctx, nil, args...)
			for _, words := range []string{"$2.00", "$1.95", "build-helper", "deepseek", self.cleo.member.Email} {
				if strings.Contains(shown, words) {
					t.Errorf("ur %s tells %s, %s, %q:\n%s", strings.Join(args, " "), person.name, person.role, words, shown)
				}
			}
		}
		person.checkPrints(ctx, []string{"SayGM (saygm)  in use", "Your network's admins were asked whether to keep using SayGM."}, "compute", "providers")
	}
}

// SayGM's requests since before are alike, whatever was asked about it meanwhile, and none names the network, a person,
// a device, an agent's record or a budget.
func (self *userOvrTeam) checkRequests(ctx context.Context, before int, roles []*userOvrRole) {
	t := self.world.t
	t.Helper()
	calls := self.world.saygm.Calls()[before:]
	if len(calls) < 3 {
		t.Fatalf("SayGM recorded %d requests, want build-helper's, test-runner's and harbor-notes's", len(calls))
	}
	ids, forbidden := userOvrRowIds(self.world.directRows(ctx, self.networkId)), []string{"acme-roles", "$5.00", "$0.05", "5000000000"}
	for _, person := range append(slices.Clone(roles), &userOvrRole{userOvrPerson: self.cleo}) {
		ids = append(ids, person.member.MemberId, person.core().Identity().SidecarId, person.core().Identity().ClientId)
		forbidden = append(forbidden, person.member.Email)
	}
	forbidden = append(forbidden, sidecartest.IdentityForms(ids...)...)
	shape := func(call *computetest.FakeInferenceCall) []string {
		body := map[string]json.RawMessage{}
		if err := json.Unmarshal(call.Body, &body); err != nil {
			t.Fatalf("read SayGM's request: %v", err)
		}
		return slices.Sorted(maps.Keys(body))
	}
	users := map[string]bool{}
	for index, call := range calls {
		if got, want := shape(call), shape(calls[0]); !slices.Equal(got, want) {
			t.Errorf("request %d to SayGM has the fields %q, and the first %q", index+1, got, want)
		}
		if call.Hotkey != calls[0].Hotkey || call.Target != calls[0].Target {
			t.Errorf("request %d to SayGM goes to %s for %s, and the first to %s for %s", index+1, call.Target, call.Hotkey, calls[0].Target, calls[0].Hotkey)
		}
		if call.User == "" || users[call.User] {
			t.Errorf("request %d to SayGM repeats the user field of another", index+1)
		}
		users[call.User] = true
		for _, form := range forbidden {
			if strings.Contains(string(call.Body), form) || strings.Contains(call.Target, form) {
				t.Errorf("request %d to SayGM holds %q", index+1, form)
			}
		}
	}
}

// Runs ur once at a terminal under a process Claude Code runs in on the person's laptop. It is refused by rule before it
// says anything of the providers.
func (self *userOvrDesk) refusedUnderClaudeCode(ctx context.Context, args ...string) {
	t := self.world.t
	t.Helper()
	runs, err := self.core().Runs()
	if err != nil {
		t.Fatal(err)
	}
	// the shell waits until the run store knows its process as Claude Code's
	const script = `read go; "$0" "$@"; echo "claude-ended $?"; exit 3`
	command := exec.CommandContext(ctx, "sh", append([]string{"-c", script, self.terminal.executable}, args...)...)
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
	shown := terminal.await(ctx, t, "claude-ended ")
	terminal.fails(ctx, t)
	if strings.Contains(shown, "SayGM") || strings.Contains(shown, "[y/N]") || !strings.Contains(shown, "never under a harness process") {
		t.Errorf("under Claude Code on %s's laptop ur %s showed:\n%s", self.name, strings.Join(args, " "), shown)
	}
}
