//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-9's TEE half: the same program on a model whose machines each keep a prompt cache of their own. Its last run is
// its approved daily schedule's.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The longest gap the device sees one machine keep the program's prefix over, and how long a machine keeps one.
	userCache9Measured = 20 * time.Minute
	userCache9Resident = 24 * time.Minute
	// The daily schedule is due this long after the suite starts, inside the day a machine's first-token time counts for.
	userCache9Due = 23 * time.Hour
)

// The system text of a Chat Completions request as a machine opens it.
func userCache9System(t testing.TB, request *userCache7Request) string {
	t.Helper()
	system := struct{ Content json.RawMessage }{}
	if err := json.Unmarshal(request.Messages[0], &system); err != nil {
		t.Fatal(err)
	}
	return userCache9Text(t, system.Content)
}

// Schedules the program daily at due from the laptop's app; Dana approves it on her phone.
func (self *userCache9Program) scheduleDaily(ctx context.Context, t testing.TB, dana *userTeePerson, due time.Time) {
	t.Helper()
	self.schedule(ctx, t, dana, userCache9Daily(due))
}

// The trigger of a daily schedule at due's hour and minute.
func userCache9Daily(due time.Time) string {
	return "daily " + due.Format("15:04")
}

// Schedules the program by trigger, in UTC, from the laptop's app; Dana approves it on her phone.
func (self *userCache9Program) schedule(ctx context.Context, t testing.TB, dana *userTeePerson, trigger string) {
	t.Helper()
	self.scheduleOn(ctx, t, &userCache9Desk{world: dana.world.World, laptop: dana.device, phone: dana.network.Clients[1], writer: dana.writer}, trigger)
}

// Where a schedule of Dana's is filed and approved: the laptop, whose record writer is, and her phone.
type userCache9Desk struct {
	world  *World
	laptop *sidecart3.T3Device
	phone  *sidecart3.T3Device
	writer *sidecar.SidecarRecord
}

// See schedule.
func (self *userCache9Program) scheduleOn(ctx context.Context, t testing.TB, desk *userCache9Desk, trigger string) {
	t.Helper()
	gate, err := desk.world.InstallApprovalGate(ctx, desk.laptop)
	if err != nil {
		t.Fatal(err)
	}
	if err := desk.writer.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	runner := desk.laptop.Sidecar().Identity()
	remove, err := self.cli.daemon.HostReportedProgramSchedulesForTest(runner.NetworkId, func(notice sidecar.ProgramScheduleNotice) {
		if notice.Err == nil {
			return
		}
		select {
		case self.unfinished <- notice.Err:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{
		Trigger: trigger, Zone: "UTC", Runner: runner.SidecarId.String(), RunnerName: "Dana's laptop",
		Tools: []string{"read", "ls"}, RunBudgetNanoUsd: 1_000_000_000, MonthBudgetNanoUsd: 10_000_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, err := self.app.Programs().ReviewSchedule(self.id.String(), string(draft))
	if err != nil {
		t.Fatalf("review the schedule %s: %v", trigger, err)
	}
	review := &sidecar.ProgramPageScheduleReview{}
	if err := json.Unmarshal([]byte(text), review); err != nil || review.ReviewId == "" {
		t.Fatalf("the schedule's review: %s, %v", text, err)
	}
	file := func(want string) *sidecar.ProgramPageScheduleFiled {
		text, err := self.app.Programs().Schedule(review.ReviewId)
		if err != nil {
			t.Fatalf("file the schedule %s: %v", trigger, err)
		}
		filed := &sidecar.ProgramPageScheduleFiled{}
		if err := json.Unmarshal([]byte(text), filed); err != nil || filed.State != want {
			t.Fatalf("the schedule is %s, not %s: %v", text, want, err)
		}
		return filed
	}
	pending := file(sidecar.ProgramPageStatePending)
	if pending.ApprovalId == nil {
		t.Fatal("the schedule waits on no approval")
	}
	if err := flushCaseRecord(ctx, desk.writer); err != nil {
		t.Fatal(err)
	}
	phone := desk.phone.Sidecar()
	approver, err := phone.ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	approver = approver.ForHost(sidecar.ApprovalHostAppLocal)
	requestSha256 := ""
	awaitPassiveVaultT3(t, ctx, "the schedule's approval on Dana's phone", func(ctx context.Context) (bool, error) {
		items, err := approver.Pending(ctx)
		if err != nil {
			return false, err
		}
		index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool {
			return item.ApprovalId == *pending.ApprovalId && item.Render != nil && item.Render.Whole()
		})
		if 0 <= index {
			requestSha256 = items[index].RequestSha256
		}
		return 0 <= index, nil
	})
	if err := approver.Decide(ctx, *pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: requestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("Dana approves the schedule on her phone: %v", err)
	}
	answers, err := phone.Record()
	if err == nil {
		err = flushCaseRecord(ctx, answers)
	}
	if err == nil {
		err = gate.Inbox().Poll(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	file(sidecar.ProgramPageStateFiled)
}

// Waits until the schedule has run the program to its end.
func (self *userCache9Program) awaitScheduled(ctx context.Context, t testing.TB, running *sidecar.Sidecar) {
	t.Helper()
	schedules, err := running.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the scheduled run's outcome", func(ctx context.Context) (bool, error) {
		rows, err := schedules.List(ctx)
		if errors.Is(err, sidecar.ErrProgramStandingHistoryUnproved) {
			// a list read while the vault syncs proves nothing yet, and Dana's next look reads it again
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.ProgramId != self.id || row.LastOutcome == "" || row.LastOutcome == sidecar.ProgramScheduleRunning {
				continue
			}
			if row.LastOutcome != sidecar.ProgramScheduleCompleted {
				return false, fmt.Errorf("the scheduled run ended as %q: %w", row.LastOutcome, self.whyUnfinished(ctx, running))
			}
			return true, nil
		}
		return false, nil
	})
}

// Why the last run did not complete, as its runner reports it just after the run's end is in the record, beside the laptop's
// agents and what its catalog lists.
func (self *userCache9Program) whyUnfinished(ctx context.Context, running *sidecar.Sidecar) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	agents := []string{}
	for _, agent := range self.harness.Agents() {
		agents = append(agents, agent.Name())
	}
	catalog := userCache9Catalog(ctx, running)
	select {
	case err := <-self.unfinished:
		if refused := (*sidecar.ProgramRunRefusedError)(nil); errors.As(err, &refused) && refused.Err != nil {
			// the person's sentence leaves out what the router said
			err = fmt.Errorf("%w (%w)", err, refused.Err)
		}
		return fmt.Errorf("%w; the laptop's agents: %q; its catalog: %s", err, agents, catalog)
	case <-ctx.Done():
		return fmt.Errorf("its runner reported no reason; the laptop's agents: %q; its catalog: %s", agents, catalog)
	}
}

// What a device's model catalog lists, why it lists no remote model where it does not, and whether its policy is current.
func userCache9Catalog(ctx context.Context, running *sidecar.Sidecar) string {
	router, err := running.InferRouter()
	if err != nil {
		return err.Error()
	}
	catalog, err := router.Catalog(ctx)
	if err != nil {
		return err.Error()
	}
	listed := []string{}
	for _, entry := range catalog.Entries() {
		listed = append(listed, fmt.Sprintf("%s-%s %s", entry.Provider, entry.Model, entry.Unavailable))
	}
	gate, err := running.ComputePolicyGate()
	if err == nil {
		_, err = gate.PolicyCurrent()
	}
	return fmt.Sprintf("%q, no remote model for %q, policy %v", listed, catalog.RemoteUnavailable(), err)
}

// The suite on the TEE model.
func TestE2eUserCache9(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserCacheStockRun(t, "CACHE-9")
	closing := newUserCacheClose(t, stock)
	args := &userTeeWorldArgs{
		Instances: userTeeMachines(2), CacheLifetime: userCache9Resident, RoutingKey: true, FirstTokenP95: userCacheTeeSlow / 2, SharedClock: true,
		// a laptop that is awake renews its claim on a run every 30 seconds, and the clock passes 20 minutes in one step
		Harness: func(settings *sidecar.HarnessSettings) {
			settings.SessionClaimDuration, settings.SessionClaimMaxDuration = time.Hour, time.Hour
		},
	}
	runUserCacheTeeCase(t, args, func(ctx context.Context, world *userCacheTeeWorld) {
		t := world.t
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			policy.Cache = &sidecar.ComputePolicyCache{BurstSeconds: uint32(userCache9Cap / time.Second)}
		})
		dana := world.addPerson(ctx, "dana-cache-suite")
		// a program's versions and its schedule's approval are written straight to the record
		for _, device := range dana.network.Clients {
			record, err := device.Sidecar().Record()
			if err == nil {
				err = record.PrepareDirectWrites(ctx)
			}
			if err != nil {
				t.Fatalf("prepare %s's record: %v", device.Name, err)
			}
		}
		dana.cli.registerUserCache9(t, slices.Concat(sidecar.ProgramDaemonMethods(dana.cli.daemon), sidecar.ProgramScheduleDaemonMethods(dana.cli.daemon))...)
		say := func(text string) { world.answer(&computetest.FakeTeeTurn{Text: text}) }
		suite := saveUserCache9Program(ctx, t, dana.running, dana.writer, dana.app, dana.cli, "harbour-suite", userTeeModel)
		began := world.seller.clock.Now()
		due := began.Add(userCache9Due).Truncate(time.Minute)
		suite.scheduleDaily(ctx, t, dana, due)
		earlier := len(world.seller.service.Calls())
		pairsBefore := len(dana.pairs())

		roots := []sidecar.HarnessAgent{}
		for run := range userCache9Runs {
			if 0 < run {
				world.seller.clock.Advance(time.Minute)
			}
			stock.at(uint64(run), userCache9Runs+2, func() { world.cut(ctx, dana) })
			if run == userCache9Parent {
				world.answerReview()
				world.answer(&computetest.FakeTeeTurn{ToolCalls: []*computetest.FakeTeeToolCall{
					{Id: "launch-1", Name: sidecar.HarnessToolAgentLaunch, Arguments: fmt.Sprintf(`{"name":"left-grader","model":%q,"instructions":%q,"tools":["read","ls"]}`, userTeeModel, userCache9Brief)},
				}})
				// the child and the run that waits for it call at once, and only the run's request holds its launch
				world.answer(&computetest.FakeTeeTurn{Match: "launch-1", ToolCalls: []*computetest.FakeTeeToolCall{
					{Id: "wait-1", Name: sidecar.HarnessToolAgentWait, Arguments: `{"agent":"left-grader"}`},
				}})
				world.answer(&computetest.FakeTeeTurn{Match: userCache9Brief, Text: "3"})
			}
			if run == userCache9Runs-1 {
				// the kept machine turns slow in the suite's last call. The device compares two machines by the first
				// token each last gave it, or the model's signed figure, so a new draw takes the other
				world.slow[world.last().InstanceId] = userCacheTeeSlow
			}
			say("4")
			if run == 1 {
				roots = append(roots, suite.runFromTerminal(ctx, t))
			} else {
				roots = append(roots, suite.run(ctx, t))
			}
			if run == 0 {
				// Dana comes back to the first run after 20 minutes and finds its prefix on the machine
				world.seller.clock.Advance(userCache9Measured)
				say("4 again")
				if err := dana.view.Prompt(roots[0].Id().String(), "Grade it once more."); err != nil {
					t.Fatal(err)
				}
				if err := roots[0].WaitForIdle(ctx); err != nil {
					t.Fatal(err)
				}
			}
		}
		calls := world.callsBesideReviews(earlier, 1)
		// two in the first run, four with the child's in the third
		if len(calls) != userCache9Runs+4 || world.seller.service.Remaining() != 0 {
			t.Fatalf("the suite made %d calls and left %d answers", len(calls), world.seller.service.Remaining())
		}
		first := readUserCache7Request(t, calls[0].Body)
		link := readUserCache9Link(t, calls[0].Body, userCache9System(t, first))
		for index, call := range calls {
			request := readUserCache7Request(t, call.Body)
			if call.Err != nil || call.InstanceId != calls[0].InstanceId {
				t.Fatalf("call %d of the suite went to %s, its first to %s: %v", index+1, call.InstanceId, calls[0].InstanceId, call.Err)
			}
			if got := readUserCache9Link(t, call.Body, userCache9System(t, request)); got != link {
				t.Fatalf("call %d of the suite has a salt or routing key of its own", index+1)
			}
			if 0 < index {
				shared := userCache7Shared(request.Messages, first.Messages)
				requireUserCache7Read(t, fmt.Sprintf("call %d of the suite", index+1), call, first.Tools[:userCache7Shared(request.Tools, first.Tools)], first.Messages[:shared])
			}
		}
		pairs := dana.pairs()
		if len(pairs) != pairsBefore+1 {
			t.Fatalf("six runs in one burst drew %d pairs of machines", len(pairs)-pairsBefore)
		}
		if kept, ok := dana.pair(roots[0].Run().Id()); !ok || kept.First.InstanceId != calls[0].InstanceId {
			t.Fatalf("the suite's pair is not its first run's on %s: %+v", calls[0].InstanceId, kept)
		}

		// a run past the burst: one call, on a machine it drew, under a salt and a key no earlier run had
		alone := func(name string, before string, run func(), links ...userCache9Link) (string, userCache9Link) {
			made, kept := len(world.seller.service.Calls()), map[sidecar.Id]bool{}
			for _, pair := range dana.pairs() {
				kept[pair.RunId] = true
			}
			say("4")
			run()
			later := world.seller.service.Calls()[made:]
			if len(later) != 1 || later[0].Err != nil || later[0].InstanceId == before || later[0].Usage.CachedInputTokens != 0 {
				t.Fatalf("%s made %d calls, the last to %s, where the faster machine is another", name, len(later), world.last().InstanceId)
			}
			own := readUserCache9Link(t, later[0].Body, userCache9System(t, readUserCache7Request(t, later[0].Body)))
			for _, other := range links {
				if own.salt == other.salt || own.key == other.key {
					t.Fatalf("%s shares a salt or a routing key with an earlier run", name)
				}
			}
			drawn := slices.DeleteFunc(dana.pairs(), func(pair *sidecar.InferTeePairForTest) bool { return kept[pair.RunId] })
			if len(drawn) != 1 || drawn[0].First.InstanceId != later[0].InstanceId {
				t.Fatalf("%s drew %d pairs of machines, not one of its own", name, len(drawn))
			}
			return later[0].InstanceId, own
		}
		// beyond the measured window; the machine it draws turns slower than the suite's as it answers, so the next day's
		// draw takes another than it did
		world.seller.clock.Advance(userCache9Late)
		for _, machine := range world.args.Instances {
			if machine.Id != calls[0].InstanceId {
				world.slow[machine.Id] = 2 * userCacheTeeSlow
			}
		}
		stock.at(userCache9Runs, userCache9Runs+2, func() { world.cut(ctx, dana) })
		seventh, seventhLink := alone("the seventh run", calls[0].InstanceId, func() { suite.run(ctx, t) }, link)
		stock.at(userCache9Runs+1, userCache9Runs+2, func() { world.cut(ctx, dana) })
		alone("the next day's scheduled run", seventh, func() {
			world.seller.clock.Advance(due.Sub(world.seller.clock.Now()) + time.Second)
			suite.awaitScheduled(ctx, t, dana.running)
		}, link, seventhLink)

		if err := flushCaseRecord(ctx, dana.writer); err != nil {
			t.Fatal(err)
		}
		suite.showRun(ctx, t, closing, dana.running, roots[userCache9Parent].Run().Id())
		// the suite's calls, the seventh run's and the next day's; the reviewer's call is in its verdict
		world.finish(ctx, closing, dana, len(calls)+2, map[string]string{"the program's instructions": userCache9Case, "a brief": userCache9Brief}, nil)
		stock.finish(t)
	})
}
