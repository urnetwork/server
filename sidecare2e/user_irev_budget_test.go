//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The real signed agent and native review budget gate on the hosted test
// network. The device's daily tally is supplied by a private fixture. No
// historic payments, broker settlements or hardware claims are inferred.
package sidecare2e

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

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

// IREV-9. Registration signs the durable subject. The Harness still has
// its separate active agent and run, and the terminal reads a real event.
func TestE2eUserIrev9(t *testing.T) {
	requireUserSdkFixture(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		evidence := installBotHiringTee(t, ctx, world)
		publishUserReviewBudget(t, ctx, world)
		worker := userBot4Turn(userPolicyTee, irevGoal, "The total is 4.")
		worker.Usage.ChargeNanoUsd = 150_000_000
		reviewer := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: userPolicyTee}, Text: []string{irevPass}, Usage: &sidecar.InferUsage{InputTokens: 120, OutputTokens: 30, ChargeNanoUsd: 40_000_000}}
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{worker, reviewer}})
		if err != nil {
			t.Fatal(err)
		}
		dana := world.addCallersWithFunding(ctx, "dana-review-budget", 1, 0)[0]
		core := dana.device.Sidecar()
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
		client, err := core.AgentsClient()
		if err != nil {
			t.Fatal(err)
		}
		run := func(name string, short bool) {
			t.Helper()
			agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: userPolicyTee, Instructions: "Check the private inventory.", Tools: []string{"read"},
				Budget:   &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: 450_000_000},
				Reviewer: &sidecar.HarnessReviewer{On: true, Model: userPolicyTee}})
			if err != nil {
				t.Fatal(err)
			}
			defer agent.Close()
			card, err := client.Card(ctx, sidecar.AgentName(agent.Name()))
			if err != nil || card == nil || card.Card == nil || card.Card.AgentId == (sidecar.Id{}) || card.Card.AgentId == agent.Id() {
				t.Fatalf("registered billing subject: %v", err)
			}
			path.run, path.active = agent.Run().Id(), agent.Id()
			path.day = &sidecar.ComputeBudget{Name: sidecar.ComputeBudgetNameAgent, SubjectId: card.Card.AgentId, Period: sidecar.ComputeBudgetPeriodDay, DeviceCounts: true, CapNanoUsd: 5_000_000_000}
			spend := uint64(3_000_000_000)
			if short {
				spend = 4_900_000_000
			}
			if err := spendReviewFixture(ledger, path.day, spend); err != nil {
				t.Fatal(err)
			}
			events := make(chan *sidecar.HarnessEvent, 16)
			unsubscribe := agent.Subscribe(func(event *sidecar.HarnessEvent) {
				switch event.Type {
				case sidecar.HarnessEventAgentStart, sidecar.HarnessEventReview, sidecar.HarnessEventAgentSettled, sidecar.HarnessEventApprovalPending, sidecar.HarnessEventUiRequest:
					select {
					case events <- event:
					case <-ctx.Done():
					}
				}
			})
			defer unsubscribe()
			if err := agent.Prompt(ctx, irevGoal, nil); err != nil {
				t.Fatal(err)
			}
			starts, reviews := 0, 0
			for {
				select {
				case event := <-events:
					switch event.Type {
					case sidecar.HarnessEventAgentStart:
						starts++
					case sidecar.HarnessEventReview:
						reviews++
						var price uint64
						var verdict sidecar.HarnessReviewVerdict
						render := sidecar.HarnessEventTerminalRendering(event.Type)
						if render == nil || !event.Decode("cost", &price) || price != 40_000_000 || !event.Decode("verdict", &verdict) || !verdict.Pass {
							t.Fatal("missing priced review")
						}
						lines, err := render(event)
						if err != nil || len(lines) < 2 || lines[len(lines)-1] != "reviewer 1 check, $0.04" {
							t.Fatalf("reviewer meter: %v", err)
						}
					case sidecar.HarnessEventAgentSettled:
						if err := agent.WaitForIdle(ctx); err != nil {
							t.Fatal(err)
						}
						var reason, message string
						if !event.Decode("stopReason", &reason) {
							t.Fatal("missing stop reason")
						}
						if short {
							if reason != sidecar.HarnessStopCheckFailed || !event.Decode("errorMessage", &message) || !strings.Contains(message, "kind 21") || !strings.Contains(message, "turn off independent review") || starts != 0 || reviews != 0 || path.calls.Load() != 0 || ledger.Room(path.day) != 100_000_000 {
								t.Fatalf("short day started or lost the choice: %s, %q", reason, message)
							}
						} else {
							if reason != sidecar.HarnessStopEnded || starts != 1 || reviews != 1 || path.calls.Load() != 2 || ledger.Room(path.day) != 260_000_000 {
								t.Fatalf("reviewed run %s, %d checks, %d dispatches, day left %d", reason, reviews, path.calls.Load(), ledger.Room(path.day))
							}
						}
						return
					default:
						t.Fatalf("unexpected request to grant or change settings: %s", event.Type)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
		}
		run("dana-short", true)
		run("dana-exact", false)
		userBot4ModelCalls(t, "the worker and the paid check", model, 2)
		if model.Remaining() != 0 {
			t.Fatal("unconsumed review reply")
		}
		checkUserModel4EvidenceTrace(t, evidence, 2, nil, nil)
		requireUserDirectCalls(t, world, 0)
	})
}
