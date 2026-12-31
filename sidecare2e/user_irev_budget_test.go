//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The real signed agent and native review budget gate on the hosted test
// network. A private fixture supplies what the day spent before the run; the
// device counts the run's own charges. No historic payments, broker
// settlements or hardware claims are inferred.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Give the existing private TEE model a 65,536 input and 4,096 output
// token ceiling. Together they cost exactly $0.15 at these two prices.
func publishUserReviewBudget(t testing.TB, ctx context.Context, world *directComputeWorld) {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("fixture catalog: %v", err)
	}
	version := versions[0]
	changed := 0
	for _, model := range version.Answer.Models {
		if model.Provider != userTeeProvider || model.Model != "testmodel" {
			continue
		}
		if len(model.Tiers) != 0 || model.CachedInputNanoUsdPerMillion != 0 {
			t.Fatal("fixture unexpectedly has another price")
		}
		model.ContextWindow = 65536
		model.MaxOutput = 4096
		model.InputNanoUsdPerMillion = 2_125_000_000
		model.OutputNanoUsdPerMillion = 2_621_093_750
		model.Tools = true
		changed++
	}
	if changed != 1 {
		t.Fatalf("expected one private model, changed %d", changed)
	}
	version.Version++
	version.PublishedTime = world.clock.Now()
	version.Answer.Version = version.Version
	version.Answer.PublishedMs = version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
}

// Bring a synthetic device tally forward without touching broker funds.
func spendReviewFixture(ledger *sidecar.BudgetLedger, day *sidecar.ComputeBudget, amount uint64) error {
	id := sidecar.NewId()
	if err := ledger.Hold(id, []*sidecar.ComputeBudget{day}, amount); err != nil {
		return err
	}
	return ledger.Settle(id, amount)
}

// The most one call can cost at the published prices.
const irevCallMost = 150_000_000

// Carries the calls of one agent, and reads what its day has left as each is
// sent. The device counts what a call was charged before the next. The
// reviewer's two checks are held before the first, so what the worker finds
// left is without the thirty cents, and it spends the rest.
type userReviewBudgetPath struct {
	backend *userBot8ScriptedTeePath
	ledger  *sidecar.BudgetLedger
	day     *sidecar.ComputeBudget
	run     sidecar.Id
	active  sidecar.Id
	// what each of the worker's calls costs, in order
	charges []uint64
	calls   atomic.Int32
}

// Reuse the admitted policy, scripted evidence, and counted model turns.
func (self *userReviewBudgetPath) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	index := int(self.calls.Add(1)) - 1
	request := call.Request
	if request == nil || request.RunId == nil || *request.RunId != self.run || request.AgentId == nil || *request.AgentId != self.active || call.Name != userPolicyTee {
		return fmt.Errorf("dispatch %d was for a different run, agent or model", index+1)
	}
	room := self.ledger.Room(self.day)
	if index < len(self.charges) {
		left := uint64(0)
		for _, charge := range self.charges[index:] {
			left += charge
		}
		if room != left {
			return fmt.Errorf("the worker's call %d found %d left, want %d beside the two held checks", index+1, room, left)
		}
		return self.backend.Infer(ctx, call, emit)
	}
	if index != len(self.charges) {
		return fmt.Errorf("extra model dispatch %d", index+1)
	}
	if room != 0 || request.ToolChoice != "none" || len(request.Tools) != 0 {
		return fmt.Errorf("unreserved or tool-bearing reviewer, room %d", room)
	}
	return self.backend.Infer(ctx, call, emit)
}

// The worker's day of work: it reads one count a call and answers with the
// last, which leaves nothing of $1.70. Then the reviewer reads the answer.
func userReviewBudgetScript(t testing.TB) (turns []*computetest.ScriptedTurn, charges []uint64, files map[string]string) {
	t.Helper()
	files = map[string]string{}
	match := &computetest.ScriptedMatch{Model: userPolicyTee, UserText: irevGoal}
	for count := 1; count <= 11; count++ {
		id, path := fmt.Sprintf("count-%d", count), fmt.Sprintf("april-%02d.txt", count)
		files[path] = fmt.Sprintf("Shelf %d has %d boxes.\n", count, 3*count)
		turns = append(turns, &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: "read", Arguments: fmt.Sprintf(`{"path":%q}`, path)}}})
		match = &computetest.ScriptedMatch{Model: userPolicyTee, AfterToolCallId: id}
	}
	turns = append(turns, &computetest.ScriptedTurn{Match: match, Text: []string{irevTotal}})
	for index, turn := range turns {
		charge := uint64(irevCallMost)
		if index == 0 {
			charge = 50_000_000
		}
		charges = append(charges, charge)
		turn.Usage = &sidecar.InferUsage{InputTokens: 13, OutputTokens: 5, ChargeNanoUsd: charge}
	}
	reviewer := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userPolicyTee}, Text: []string{irevPass}, Usage: &sidecar.InferUsage{InputTokens: 120, OutputTokens: 30, ChargeNanoUsd: 40_000_000}}
	return append(turns, reviewer), charges, files
}

// The device's own count of one agent's day, as `ur compute budget` prints it
// and answers it to a script.
func (self *userReviewTerminal) agentDay(t testing.TB, ctx context.Context, name, left string) *sidecar.ComputeBudgetRow {
	t.Helper()
	rows := []*sidecar.ComputeBudgetRow{}
	raw := self.run(t, ctx, "compute", "budget", "--json")
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		t.Fatalf("ur compute budget --json: %v\n%s", err, raw)
	}
	index := slices.IndexFunc(rows, func(row *sidecar.ComputeBudgetRow) bool {
		return row.Subject == sidecar.ComputeBudgetNameAgent && row.Name == name && row.Period == "day"
	})
	if index < 0 {
		t.Fatalf("ur compute budget lists no day of %s: %s", name, raw)
	}
	line := fmt.Sprintf("agent %s (%s): $5.00 a day, %s left\n", rows[index].SubjectId, name, left)
	if text := self.run(t, ctx, "compute", "budget"); !strings.Contains(text, line) {
		t.Fatalf("ur compute budget does not show %q:\n%s", line, text)
	}
	return rows[index]
}

// What Dana gives as her reason to raise the day.
const irevRaise = "Room for the independent review"

// The app's half of a budget raise: kind 21 filed for a person to decide on
// another of their devices, which sees the whole raise and refuses it.
// Under chaos evs' answer to the push that files it, or to the one that refuses it, is lost: it is asked and answered once.
func declineUserReviewRaise(t testing.TB, ctx context.Context, closing *caseClose, desk *userReviewTerminal, requester, approver *sidecart3.T3Device, day *sidecar.ComputeBudgetRow, world *World, qualification *userReviewQualification) {
	t.Helper()
	raw, err := json.Marshal(&sidecar.ComputeBudgetRaiseArgs{AgentId: &day.SubjectId, Period: "day", AmountNanoUsd: 10_000_000_000, CurrentNanoUsd: day.CapNanoUsd, Summary: irevRaise})
	if err != nil {
		t.Fatal(err)
	}
	filed := qualification.disturb(t, world, userLostPushOf(requester.Sidecar().Identity().ClientId, sidecar.Id{}, nil))
	answer, err := desk.app.Compute().RaiseBudget(string(raw))
	pending := userReviewJson[sidecar.ComputeBudgetRaiseResult](t, answer, err)
	if pending.Outcome != sidecar.ComputeBudgetRaisePending || pending.ApprovalId == nil {
		t.Fatalf("the app's budget raise did not wait for a person: %s", answer)
	}
	records := []*sidecar.SidecarRecord{}
	for _, device := range []*sidecart3.T3Device{requester, approver} {
		record, err := device.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	if err := flushCaseRecord(ctx, records[0]); err != nil {
		t.Fatal(err)
	}
	filed()
	approvals, err := approver.Sidecar().ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	find := func() *sidecar.SidecarRequestItem {
		t.Helper()
		items, err := approvals.Pending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) > 1 {
			t.Fatalf("one raise filed %d requests", len(items))
		}
		if index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == *pending.ApprovalId }); index >= 0 {
			return items[index]
		}
		return nil
	}
	item := find()
	if item == nil || item.Render == nil || item.Render.Summary != irevRaise || !strings.Contains(item.Render.Text(), "$10.00") {
		t.Fatal("the other device did not show the raise and its amount")
	}
	closing.Plant(closing.currentCapture(), "a request's reason", irevRaise)
	closing.Screens().Showed("dana's phone", "the raise", item.Render.Text())
	closing.Screens().Says("dana's phone", "the raise", irevRaise, "$10.00")
	refused := qualification.disturb(t, world, userLostPushOf(approver.Sidecar().Identity().ClientId, sidecar.Id{}, nil))
	if err := approvals.Decide(ctx, *pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionDeny, RequestSha256: item.RequestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("refuse the raise: %v", err)
	}
	if err := flushCaseRecord(ctx, records[1]); err != nil {
		t.Fatal(err)
	}
	refused()
	if find() != nil {
		t.Fatal("a refused raise still waits")
	}
}

// Puts a member's devices behind the ordinary approval gate, their requests
// and decisions on the member's vault.
func gateUserReviewDevices(t testing.TB, ctx context.Context, world *World, requester *sidecart3.T3Device, devices ...*sidecart3.T3Device) {
	t.Helper()
	for _, device := range append([]*sidecart3.T3Device{requester}, devices...) {
		evs, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		record, err := device.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
			t.Fatalf("bind %s's record: %v", device.Name, err)
		}
	}
	if _, err := world.InstallApprovalGate(ctx, requester); err != nil {
		t.Fatal(err)
	}
}

// IREV-9. Dana's agents have $5 a day. The two checks of the reviewer she
// chose cost at most thirty cents, which the terminal tells her before she
// agrees. Registration signs the durable subject the day is counted for; the
// Harness keeps its separate active agent and run.
func TestE2eUserIrev9(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserReview(t, "IREV-9", 3)
	closing := closeUserReview(t, "IREV-9", "the case reads the agent's day to the cent after each step, and the paid broker takes no call")
	directory := userReviewRuntimeDirectory(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		installBotHiringTee(t, ctx, world)
		publishUserReviewBudget(t, ctx, world)
		// the new price restarted the broker, and callers read its new projection
		world.awaitBroker(ctx)
		turns, charges, files := userReviewBudgetScript(t)
		// how each call of one run more ends, whose reviewer is not heard
		unheardCalls := []error{}
		evidence := newUserModelTeePathOf(t, ctx, world.clock, len(turns)+2)
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
		if err != nil {
			t.Fatal(err)
		}
		devices := world.addCallersWithFunding(ctx, "dana-review-budget", 2, 0)
		dana, phone := devices[0], devices[1].device
		core := dana.device.Sidecar()
		gateUserReviewDevices(t, ctx, world.World, dana.device, phone)
		ledger, err := core.BudgetLedger()
		if err != nil {
			t.Fatal(err)
		}
		path := &userReviewBudgetPath{ledger: ledger, charges: charges, backend: &userBot8ScriptedTeePath{evidence: evidence, model: model, policy: world.policy}}
		infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
			Device: core, Policy: dana.policyDevice.Gate, PolicyStore: dana.policyDevice.Store,
			BrokerHttp: world.apiClient(), Egress: dana.egress, ProviderRoots: world.provider.RootCAs(),
			Marks: directFixtureMarks{device: core}, TeePath: path,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := infer.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		workspace := t.TempDir()
		harness.SetHost(userBotFileWorkspace(workspace))
		workspace = harness.WorkspaceParentForTest()
		desk := newUserReviewTerminal(t, ctx, directory, "dana-budget", core)
		// opens the agent in the app, its reviewer chosen in the terminal first and
		// the counts in its folder, and brings its day to what is left
		open := func(name string, spent uint64, left string) sidecar.HarnessAgent {
			t.Helper()
			desk.confirm(t, ctx, "Up to $0.15 a check. The run holds $0.30 at its start.", "y", "harness", "reviewer", userPolicyTee, "--agent="+name)
			folder := desk.openIn(t, workspace, name, userPolicyTee)
			agent := folder.agent
			folder.write(t, files)
			view := desk.agentDay(t, ctx, name, "$5.00")
			if view.SubjectId == agent.Id() || view.CapNanoUsd != 5_000_000_000 {
				t.Fatalf("%s's day counts its active Harness agent instead of its registration", name)
			}
			path.run, path.active = agent.Run().Id(), agent.Id()
			path.day = &sidecar.ComputeBudget{Name: sidecar.ComputeBudgetNameAgent, SubjectId: view.SubjectId, Period: sidecar.ComputeBudgetPeriodDay, DeviceCounts: true, CapNanoUsd: uint64(view.CapNanoUsd)}
			if err := spendReviewFixture(ledger, path.day, spent); err != nil {
				t.Fatal(err)
			}
			desk.agentDay(t, ctx, name, left)
			return agent
		}

		const short, exact = "dana-short", "dana-exact"
		agent := open(short, 4_900_000_000, "$0.10")
		if err := desk.view.Prompt(agent.Id().String(), irevGoal); err != nil {
			t.Fatal(err)
		}
		refusesStart := func(turn *userReviewTurn, calls int32, left string) {
			t.Helper()
			if turn.reason != sidecar.HarnessStopCheckFailed || turn.starts != 0 || turn.checks != 0 || path.calls.Load() != calls ||
				!strings.Contains(turn.message, "Raise the budget or turn off independent review: compute budget exceeded: the agent budget for the day has "+left+" left") {
				t.Fatalf("the short day started, or lost the choice: %s, %q, %d starts, %d checks", turn.reason, turn.message, turn.starts, turn.checks)
			}
		}
		refusesStart(desk.turn(t, ctx, agent), 0, "$0.10")
		// both things it offered are there to take: a raise a person decides, and
		// the switch, and neither changed anything by itself
		day := desk.agentDay(t, ctx, short, "$0.10")
		declineUserReviewRaise(t, ctx, closing, desk, dana.device, phone, day, world.World, qualification)
		desk.agentDay(t, ctx, short, "$0.10")
		desk.confirm(t, ctx, `Turn off independent review for new runs of agent "`+short+`"?`, "y", "harness", "reviewer", "none", "--agent="+short)
		raw, err := desk.view.Reviewers()
		if choice, chosen := userReviewJson[sidecar.HarnessReviewers](t, raw, err).Agents[short]; !chosen || choice.On {
			t.Fatal("the app still shows the reviewer the terminal turned off")
		}
		if err := desk.view.Close(agent.Id().String()); err != nil {
			t.Fatal(err)
		}

		// One agent more has $0.45, a call and the two checks. What its reviewer said is lost once the model was asked, so
		// that check is counted at the most it can cost, once, and the hold of the second comes back. Fifteen cents hold no two
		// checks, so asking again starts nothing by itself.
		costs := func(turn *computetest.ScriptedTurn, charge uint64) *computetest.ScriptedTurn {
			turn.Usage = &sidecar.InferUsage{InputTokens: 13, OutputTokens: 5, ChargeNanoUsd: charge}
			return turn
		}
		qualification.losesVerdict(t, model, costs(userReviewSays(userPolicyTee, irevPass), 40_000_000), 0,
			[]*computetest.ScriptedTurn{costs(userReviewSays(userPolicyTee, irevTotal), irevCallMost)}, func() *userReviewTurn {
				const unheard = "dana-unheard"
				path.charges, unheardCalls = []uint64{irevCallMost}, []error{nil, computetest.ErrScriptedStreamCut}
				agent := open(unheard, 4_550_000_000, "$0.45")
				ask := func() *userReviewTurn {
					if err := desk.view.Prompt(agent.Id().String(), irevGoal); err != nil {
						t.Fatal(err)
					}
					return desk.turn(t, ctx, agent)
				}
				lost := ask()
				desk.agentDay(t, ctx, unheard, "$0.15")
				refusesStart(ask(), 2, "$0.15")
				desk.agentDay(t, ctx, unheard, "$0.15")
				if err := desk.view.Close(agent.Id().String()); err != nil {
					t.Fatal(err)
				}
				path.charges = charges
				path.calls.Store(0)
				return lost
			})
		if err := model.Script(turns...); err != nil {
			t.Fatal(err)
		}
		agent = open(exact, 3_000_000_000, "$2.00")
		// the terminal the prompt is typed in carries the reviewer's own line
		output := desk.prompt(t, ctx, exact, irevGoal, irevTotal, "reviewer 1 check, $0.04")
		turn := desk.turn(t, ctx, agent)
		var price uint64
		var verdict sidecar.HarnessReviewVerdict
		if turn.reason != sidecar.HarnessStopEnded || turn.starts != 1 || turn.checks != 1 || int(path.calls.Load()) != len(turns) {
			t.Fatalf("reviewed run %s, %q, %d starts, %d checks, %d dispatches", turn.reason, turn.message, turn.starts, turn.checks, path.calls.Load())
		}
		// the meter counts down the agent's own day, which the two checks were held on
		// first
		for _, left := range []string{"$0.05 | budget left $1.65 (day)", "$1.55 | budget left $0.15 (day)"} {
			if !strings.Contains(output, left) {
				t.Errorf("the terminal's meter never showed %q:\n%s", left, output)
			}
		}
		// and the run itself spent all of the $1.70 they left
		if !slices.Contains(turn.charges, 1_700_000_000) {
			t.Fatalf("the app's meter counted the run at %v", turn.charges)
		}
		if !turn.reviews[0].Decode("cost", &price) || price != 40_000_000 || !turn.reviews[0].Decode("verdict", &verdict) || !verdict.Pass {
			t.Fatal("the app's check has no price or did not pass")
		}
		if strings.Count(output, "Reviewed before delivery · passed") != 1 || !strings.Contains(output, "$0.15 this call") {
			t.Fatalf("the terminal does not show the call and its one check apart:\n%s", output)
		}
		// $5.00 less $3.00, the run's $1.70 and the one check's $0.04: the unused
		// twenty-six cents of the two holds came back
		desk.agentDay(t, ctx, exact, "$0.26")
		// the lost verdict alone broke off, and nothing was asked again for it
		userBot4ModelCallsEnding(t, "the worker and the paid check", model, append(unheardCalls, make([]error, len(turns))...)...)
		if model.Remaining() != 0 {
			t.Fatal("unconsumed review reply")
		}
		checkUserModel4EvidenceTrace(t, evidence, int32(len(turns)+len(unheardCalls)), make([]error, len(turns)+len(unheardCalls))...)
		requireUserDirectCalls(t, world, 0)
		closing.Screens().Showed("dana's laptop", "ur harness", output)
		closing.Screens().Says("dana's laptop", "ur harness", irevTotal, "reviewer 1 check, $0.04")
		finishUserReview(ctx, t, closing, "dana's laptop", desk.shown(), map[string]string{"a prompt": irevGoal, "an answer": irevTotal})
		qualification.finish(t)
	}, closing.join)
}
