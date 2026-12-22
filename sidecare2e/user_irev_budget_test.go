//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The real signed agent and native review budget gate on the hosted test
// network. The device's daily tally is supplied by a private fixture. No
// historic payments, broker settlements or hardware claims are inferred.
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

// At worker dispatch the two holds must already be present. Charge the
// same agent's other synthetic work and the worker's own receipt before
// returning to the reviewer. Neither may use the held thirty cents.
type userReviewBudgetPath struct {
	backend *userBot8ScriptedTeePath
	ledger  *sidecar.BudgetLedger
	day     *sidecar.ComputeBudget
	run     sidecar.Id
	active  sidecar.Id
	calls   atomic.Int32
}

// Reuse the admitted policy, scripted evidence, and counted model turns.
func (self *userReviewBudgetPath) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	index := self.calls.Add(1)
	request := call.Request
	if request == nil || request.RunId == nil || *request.RunId != self.run || request.AgentId == nil || *request.AgentId != self.active || call.Name != userPolicyTee {
		return fmt.Errorf("dispatch %d was for a different run, agent or model", index)
	}
	room := self.ledger.Room(self.day)
	switch index {
	case 1:
		if room != 1_700_000_000 {
			return fmt.Errorf("expected the two outstanding holds before work, room %d", room)
		}
		if err := spendReviewFixture(self.ledger, self.day, 1_550_000_000); err != nil {
			return err
		}
	case 2:
		if room != 0 || request.ToolChoice != "none" || len(request.Tools) != 0 {
			return fmt.Errorf("unreserved or tool-bearing reviewer, room %d", room)
		}
	default:
		return fmt.Errorf("extra model dispatch %d", index)
	}
	if err := self.backend.Infer(ctx, call, emit); err != nil {
		return err
	}
	if index == 1 {
		return spendReviewFixture(self.ledger, self.day, 150_000_000)
	}
	return nil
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
	line := fmt.Sprintf("agent    %s  $5.00 a day, %s left  %s\n", rows[index].SubjectId, left, name)
	if text := self.run(t, ctx, "compute", "budget"); !strings.Contains(text, line) {
		t.Fatalf("ur compute budget does not show %q:\n%s", line, text)
	}
	return rows[index]
}

// The app's half of a budget raise: kind 21 filed for a person to decide on
// another of their devices, which sees the whole raise and refuses it.
func declineUserReviewRaise(t testing.TB, ctx context.Context, world *directComputeWorld, desk *userReviewTerminal, requester, approver *sidecart3.T3Device, day *sidecar.ComputeBudgetRow) {
	t.Helper()
	const summary = "Room for the independent review"
	raw, err := json.Marshal(&sidecar.ComputeBudgetRaiseArgs{AgentId: &day.SubjectId, Period: "day", AmountNanoUsd: 10_000_000_000, CurrentNanoUsd: day.CapNanoUsd, Summary: summary})
	if err != nil {
		t.Fatal(err)
	}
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
	if err := records[0].Flush(ctx); err != nil {
		t.Fatal(err)
	}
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
		if index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == *pending.ApprovalId }); index >= 0 {
			return items[index]
		}
		return nil
	}
	item := find()
	if item == nil || item.Render == nil || item.Render.Summary != summary || !strings.Contains(item.Render.Text(), "$10.00") {
		t.Fatal("the other device did not show the raise and its amount")
	}
	if err := approvals.Decide(ctx, *pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionDeny}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("refuse the raise: %v", err)
	}
	if err := records[1].Flush(ctx); err != nil {
		t.Fatal(err)
	}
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
	directory := userReviewRuntimeDirectory(t)
	qualification := qualifyUserReview(t, "IREV-9", 3)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		evidence := installBotHiringTee(t, ctx, world)
		publishUserReviewBudget(t, ctx, world)
		// the new price restarted the broker, and callers read its new projection
		world.awaitBroker(ctx)
		worker := userBot4Turn(userPolicyTee, irevGoal, "The total is 4.")
		worker.Usage.ChargeNanoUsd = 150_000_000
		reviewer := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userPolicyTee}, Text: []string{irevPass}, Usage: &sidecar.InferUsage{InputTokens: 120, OutputTokens: 30, ChargeNanoUsd: 40_000_000}}
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{worker, reviewer}})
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
		path := &userReviewBudgetPath{ledger: ledger, backend: &userBot8ScriptedTeePath{evidence: evidence, model: model, policy: world.policy}}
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
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		desk := newUserReviewTerminal(t, ctx, directory, "dana-budget", core)
		// opens the agent in the app, its reviewer chosen in the terminal first, and
		// brings its day to what is left
		open := func(name string, spent uint64, left string) sidecar.HarnessAgent {
			t.Helper()
			desk.confirm(t, ctx, "Up to $0.15 a check. The run holds $0.30 at its start.", "y", "harness", "reviewer", userPolicyTee, "--agent="+name)
			agent := desk.open(t, name, userPolicyTee)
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
		qualification.checkpoint(t, world.World)
		if err := desk.view.Prompt(agent.Id().String(), irevGoal); err != nil {
			t.Fatal(err)
		}
		turn := desk.turn(t, ctx, agent)
		if turn.reason != sidecar.HarnessStopCheckFailed || turn.starts != 0 || turn.checks != 0 || path.calls.Load() != 0 ||
			!strings.Contains(turn.message, "Raise the budget (kind 21) or turn off independent review") {
			t.Fatalf("the short day started, or lost the choice: %s, %q, %d starts, %d checks", turn.reason, turn.message, turn.starts, turn.checks)
		}
		// both things it offered are there to take: a raise a person decides, and
		// the switch, and neither changed anything by itself
		day := desk.agentDay(t, ctx, short, "$0.10")
		declineUserReviewRaise(t, ctx, world, desk, dana.device, phone, day)
		desk.agentDay(t, ctx, short, "$0.10")
		desk.confirm(t, ctx, `Turn off independent review for new runs of agent "`+short+`"?`, "y", "harness", "reviewer", "none", "--agent="+short)
		raw, err := desk.view.Reviewers()
		if choice, chosen := userReviewJson[sidecar.HarnessReviewers](t, raw, err).Agents[short]; !chosen || choice.On {
			t.Fatal("the app still shows the reviewer the terminal turned off")
		}
		if err := desk.view.Close(agent.Id().String()); err != nil {
			t.Fatal(err)
		}

		qualification.checkpoint(t, world.World)
		agent = open(exact, 3_000_000_000, "$2.00")
		// the terminal the prompt is typed in carries the reviewer's own line
		output := desk.prompt(t, ctx, exact, irevGoal, "The total is 4.", "reviewer 1 check, $0.04")
		turn = desk.turn(t, ctx, agent)
		var price uint64
		var verdict sidecar.HarnessReviewVerdict
		if turn.reason != sidecar.HarnessStopEnded || turn.starts != 1 || turn.checks != 1 || path.calls.Load() != 2 {
			t.Fatalf("reviewed run %s, %q, %d starts, %d checks, %d dispatches", turn.reason, turn.message, turn.starts, turn.checks, path.calls.Load())
		}
		if !turn.reviews[0].Decode("cost", &price) || price != 40_000_000 || !turn.reviews[0].Decode("verdict", &verdict) || !verdict.Pass {
			t.Fatal("the app's check has no price or did not pass")
		}
		if strings.Count(output, "Reviewed before delivery · passed") != 1 || !strings.Contains(output, "$0.15 this call") {
			t.Fatalf("the terminal does not show the call and its one check apart:\n%s", output)
		}
		// $5.00 less $3.00, the run's $1.70 and the one check's $0.04: the unused
		// twenty-six cents of the two holds came back
		qualification.checkpoint(t, world.World)
		desk.agentDay(t, ctx, exact, "$0.26")
		userBot4ModelCalls(t, "the worker and the paid check", model, 2)
		if model.Remaining() != 0 {
			t.Fatal("unconsumed review reply")
		}
		checkUserModel4EvidenceTrace(t, evidence, 2, nil, nil)
		requireUserDirectCalls(t, world, 0)
		qualification.finish(t)
	})
}
