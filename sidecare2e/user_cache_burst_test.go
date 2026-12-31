//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-9's direct half: a program's runs in one burst on a model whose provider keeps a prefix for 30 minutes. Dana's
// program is hers in the record, and its runs start from the app, from ur and, the next day, by its approved schedule.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userCache9Runs = 6
	// The suite's run that launches a child, from 0.
	userCache9Parent = 2
	// The seventh run starts this long after the sixth's last call.
	userCache9Late = 25 * time.Minute
	// The policy's cap on a burst, and the direct model's lifetime.
	userCache9Cap = 30 * time.Minute

	userCache9Case  = "Grade the fixture harbour answer against its rubric and give one number."
	userCache9Brief = "Grade the left pier's answer alone."
)

// The parts of a call a provider can link two runs by.
type userCache9Link struct {
	salt string
	key  string
}

// The salt line that opens the request's system text and the routing key beside it, which must be that salt's.
func readUserCache9Link(t testing.TB, body []byte, system string) userCache9Link {
	t.Helper()
	request := struct {
		Key string `json:"prompt_cache_key"`
	}{}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	salt, _ := sidecar.InferCacheSaltCut(system)
	key, err := sidecar.InferCacheSaltRoutingKey(salt)
	if err != nil || request.Key != key {
		t.Fatalf("the request's routing key %q is not its salt's %q: %v", request.Key, key, err)
	}
	return userCache9Link{salt: salt, key: key}
}

// The text of a message's content, one string or a list of parts.
func userCache9Text(t testing.TB, content json.RawMessage) string {
	t.Helper()
	text := ""
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	parts := []struct{ Text string }{}
	if err := json.Unmarshal(content, &parts); err != nil || len(parts) == 0 {
		t.Fatalf("a system message holds no text: %v", err)
	}
	return parts[0].Text
}

// One of Dana's programs on her laptop.
type userCache9Program struct {
	id      sidecar.Id
	name    string
	app     *sdk.Sidecar
	cli     *userGatewayCli
	harness *sidecar.Harness
	// why the schedule's runs did not complete, first first, in the words no view shows
	unfinished chan error
}

// Saves a program of one agent on model as Dana confirms it.
func saveUserCache9Program(ctx context.Context, t testing.TB, running *sidecar.Sidecar, writer *sidecar.SidecarRecord, app *sdk.Sidecar, cli *userGatewayCli, name string, model string) *userCache9Program {
	t.Helper()
	harness, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	store, err := running.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: name, Description: "Grades the fixture harbour answers", Entry: name,
		Agents: []sidecar.ProgramAgent{{Role: "Grader", Spec: sidecar.HarnessAgentSpec{
			Name: name, Profile: sidecar.HarnessProfileLocal, Model: model, Instructions: userCache9Case,
			Tools: []string{"read", "ls", sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentWait},
			// each run's calls are the program's alone, on the one machine it drew
			Hedge:    sidecar.HarnessHedgeOff,
			Reviewer: &sidecar.HarnessReviewer{Model: "auto", On: false},
		}}}, Trusted: true}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save %s: %v", name, err)
	}
	if err := flushCaseRecord(ctx, writer); err != nil {
		t.Fatal(err)
	}
	return &userCache9Program{id: program.Id, name: name, app: app, cli: cli, harness: harness, unfinished: make(chan error, 8)}
}

// Runs start and gives the one agent it added, once its first turn has ended.
func (self *userCache9Program) started(ctx context.Context, t testing.TB, start func()) sidecar.HarnessAgent {
	t.Helper()
	before := map[sidecar.Id]bool{}
	for _, agent := range self.harness.Agents() {
		before[agent.Id()] = true
	}
	start()
	added := []sidecar.HarnessAgent{}
	for _, agent := range self.harness.Agents() {
		// a child has a name of its own
		if !before[agent.Id()] && strings.HasPrefix(agent.Name(), self.name) {
			added = append(added, agent)
		}
	}
	if len(added) != 1 {
		t.Fatalf("a run of the program added %d agents of its own", len(added))
	}
	if err := added[0].WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
	return added[0]
}

// Runs the program from the app.
func (self *userCache9Program) run(ctx context.Context, t testing.TB) sidecar.HarnessAgent {
	t.Helper()
	return self.started(ctx, t, func() {
		if _, err := self.app.Programs().Run(self.id.String(), "{}"); err != nil {
			t.Fatalf("run the program from the app: %v", err)
		}
	})
}

// Runs it from a terminal. ur asks only where a harness runs it.
func (self *userCache9Program) runFromTerminal(ctx context.Context, t testing.TB) sidecar.HarnessAgent {
	t.Helper()
	return self.started(ctx, t, func() {
		output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, "program", "run", self.id.String()))
		if err != nil || !bytes.Contains(output, []byte("Started program "+self.id.String())) {
			t.Fatalf("ur program run: %v\n%s", err, output)
		}
	})
}

// Shows closing what Dana reads of one of the program's runs in a terminal: its tree, with the launch of its child, and
// its first call as it was sent. Her app follows the agents she opened in it, and a program's runs are none of those.
func (self *userCache9Program) showRun(ctx context.Context, t testing.TB, closing *caseClose, running *sidecar.Sidecar, runId sidecar.Id) {
	t.Helper()
	serveUserHarnessShow(t, self.cli.daemon, running)
	for _, view := range []struct {
		name string
		args []string
		says []string
	}{
		{name: "the run's tree", says: []string{"left-grader", userCache9Brief}},
		{name: "the run's first call as it was sent", args: []string{"--call=1"}, says: []string{userCache9Case}},
	} {
		shown := self.cli.converse(ctx, nil, append([]string{"harness", "show", runId.String()}, view.args...)...)
		if shown.err != nil {
			t.Fatalf("ur harness show, %s: %v\n%s", view.name, shown.err, shown.output)
		}
		closing.Screens().Showed(userTeeLaptop, view.name, shown.output)
		closing.Screens().Says(userTeeLaptop, view.name, view.says...)
	}
}

// The suite on a direct model whose cache lasts as long as the policy's cap.
func TestE2eUserCache9Direct(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserCacheStockRun(t, "CACHE-9")
	closing := newUserCacheClose(t, stock)
	model := &userCacheFormsModel{id: "fixture-responses", family: "synthetic-r", api: sidecar.InferApiResponses,
		cache: userCacheFormsMarked(map[time.Duration]int64{userCache9Cap: 125, 12 * time.Hour: 250})}
	model.cache.RoutingKey = protocol.InferCatalogCacheRoutingKey_INFER_CATALOG_CACHE_ROUTING_KEY_PROMPT_CACHE_KEY
	// the turns the run that launches a child still has before its answer: it launches, then waits
	var launching atomic.Int64
	respond := func(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
		answer := &computetest.FakeInferenceTurn{Deltas: []string{"4"}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 16}}
		if userCacheIsReview(call.Body) {
			answer.Deltas = []string{irevPass}
			return answer
		}
		isChild := bytes.Contains(call.Body, []byte(userCache9Brief)) && !bytes.Contains(call.Body, []byte("launch-1"))
		if isChild || launching.Load() == 0 {
			return answer
		}
		launch := &computetest.ScriptedToolCall{Id: "launch-1", Name: sidecar.HarnessToolAgentLaunch,
			Arguments: fmt.Sprintf(`{"name":"left-grader","model":%q,"instructions":%q,"tools":["read","ls"]}`, model.name(), userCache9Brief)}
		if launching.Add(-1) == 0 {
			launch = &computetest.ScriptedToolCall{Id: "wait-1", Name: sidecar.HarnessToolAgentWait, Arguments: `{"agent":"left-grader"}`}
		}
		answer.Deltas, answer.ToolCalls = nil, []*computetest.ScriptedToolCall{launch}
		return answer
	}
	seller := newUserCacheFormsSeller([]*userCacheFormsModel{model}, respond)
	family := seller.policy
	seller.policy = func(policy *sidecar.ComputePolicy) {
		family(policy)
		policy.Cache = &sidecar.ComputePolicyCache{BurstSeconds: uint32(userCache9Cap / time.Second)}
	}
	// her runs' clock is the provider's, so an hour on one is an hour on the other, and her schedules' is the same one,
	// whose moves wake what waits on it
	var clock *cacheStackClock
	provider := seller.provider
	seller.provider = func(args *computetest.FakeInferenceProviderArgs) {
		clock = newCacheStackClock(args.Clock.(*directFixtureClock))
		provider(args)
	}
	seller.device = func(settings *sidecar.SidecarSettings) {
		settings.Harness.SetClockForTest(clock.directFixtureClock)
		settings.Program.SetScheduleClockForTest(clock)
	}
	runUserCacheFormsCase(t, seller, time.Time{}, func(ctx context.Context, world *userCacheFormsWorld) {
		t := world.t
		dana := newUserCacheFormsDevice(t, ctx, world, "dana-cache-direct-suite")
		running := dana.device.Sidecar()
		executable := os.Getenv("UR_START3_CLI")
		if !filepath.IsAbs(executable) {
			t.Fatal("the journey needs the ur binary: an absolute UR_START3_CLI")
		}
		cli := newUserModelPolicyCli(t, ctx, executable, running, userCacheFormsHarnessMethods(running)...)
		cli.registerUserCache9(t, slices.Concat(sidecar.ProgramDaemonMethods(cli.daemon), sidecar.ProgramScheduleDaemonMethods(cli.daemon))...)
		app := openUserCache9App(t, cli)
		dana.harness.SetHost(userModelTerminalWorkspace(t.TempDir()))
		suite := saveUserCache9Program(ctx, t, running, dana.record, app, cli, "harbour-suite", model.name())
		// the schedule's card shows the provider's disclosure, which her phone reads from the policy it verified
		if err := sidecar.InstallComputePolicyForTest(dana.other.core, dana.other.policyDevice.Store, dana.other.policyDevice.Gate); err != nil {
			t.Fatal(err)
		}
		due := clock.Now().Add(userCache9Due).Truncate(time.Minute)
		suite.scheduleOn(ctx, t, &userCache9Desk{world: world.World, laptop: dana.device, phone: dana.other.device, writer: dana.record}, userCache9Daily(due))

		read := func(call *computetest.FakeInferenceCall) (userCache9Link, *userCacheFormsRequest) {
			request := readUserCacheFormsRequest(t, model.api, call.Body)
			system := struct{ Content json.RawMessage }{}
			if err := json.Unmarshal([]byte(request.blocks[0]), &system); err != nil {
				t.Fatal(err)
			}
			return readUserCache9Link(t, call.Body, userCache9Text(t, system.Content)), request
		}
		roots := []sidecar.HarnessAgent{}
		for run := range userCache9Runs {
			if 0 < run {
				world.clock.Advance(30 * time.Second)
			}
			stock.at(uint64(run), userCache9Runs+2, func() { world.cut(ctx, fmt.Sprintf("run %d", run+1), dana) })
			if run == userCache9Parent {
				launching.Store(2)
			}
			started := suite.run
			if run == 1 {
				started = suite.runFromTerminal
			}
			roots = append(roots, started(ctx, t))
		}
		// within the 30 minutes after the sixth run's last call, and after the first's
		world.clock.Advance(userCache9Late)
		stock.at(userCache9Runs, userCache9Runs+2, func() { world.cut(ctx, "the seventh run", dana) })
		suite.run(ctx, t)
		made := world.provider.Calls()
		calls := slices.DeleteFunc(slices.Clone(made), func(call *computetest.FakeInferenceCall) bool { return userCacheIsReview(call.Body) })
		// seven runs, and in the third the wait, the answer, the child's own call and its delivery's review
		if len(calls) != userCache9Runs+1+3 || len(made) != len(calls)+1 || len(world.provider.Refusals()) != 0 {
			t.Fatalf("seven runs made %d calls and %d reviews, and the seller refused %d", len(calls), len(made)-len(calls), len(world.provider.Refusals()))
		}
		link, first := read(calls[0])
		for index, call := range calls[1:] {
			own, request := read(call)
			if own != link {
				t.Errorf("call %d has a salt or routing key of its own", index+2)
			}
			shared := len(first.members["tools"])
			for _, block := range first.blocks[:first.head+1] {
				shared += len(block)
			}
			if !slices.Equal(request.blocks[:first.head+1], first.blocks[:first.head+1]) {
				t.Errorf("call %d has another head than the first run's", index+2)
			}
			if want := uint64(shared / userCacheFormsTokenBytes); call.Usage.CachedInputTokens < want*95/100 || want < 1024 {
				t.Errorf("call %d read %d tokens of the %d in the burst's head", index+2, call.Usage.CachedInputTokens, want)
			}
		}

		stock.at(userCache9Runs+1, userCache9Runs+2, func() { world.cut(ctx, "the next day's scheduled run", dana) })
		if early := len(world.provider.Calls()); early != len(made) {
			t.Fatalf("%d calls were made before the schedule was due", early-len(made))
		}
		clock.AdvanceTo(due.Add(time.Second))
		suite.awaitScheduled(ctx, t, running)
		last := world.provider.Calls()
		if len(last) != len(made)+1 {
			t.Fatalf("the next day's scheduled run made %d calls", len(last)-len(made))
		}
		if own, _ := read(last[len(made)]); own.salt == link.salt || own.key == link.key || last[len(made)].Usage.CachedInputTokens != 0 {
			t.Fatal("the next day's scheduled run is linked to the day before's")
		}
		world.checkCharges(ctx, map[*userCacheFormsDevice][]*computetest.FakeInferenceCall{dana: last})
		// the reviewer's call is in its verdict
		dana.requireRecord(t, ctx, len(last)-1)
		suite.showRun(ctx, t, closing, running, roots[userCache9Parent].Run().Id())
		world.requirePrivate(closing, map[string]string{"the program's instructions": userCache9Case, "a brief": userCache9Brief}, nil)
		closing.finish(ctx, t)
		stock.finish(t)
	})
}

// Adds methods to cli's daemon, those that serve the networks it hosts.
func (self *userGatewayCli) registerUserCache9(t testing.TB, methods ...*sidecar.DaemonMethod) {
	t.Helper()
	for _, method := range methods {
		if err := self.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
}

// The desktop app on cli's daemon.
func openUserCache9App(t testing.TB, cli *userGatewayCli) *sdk.Sidecar {
	t.Helper()
	directory := ""
	for _, line := range cli.env {
		if value, ok := strings.CutPrefix(line, "XDG_RUNTIME_DIR="); ok {
			directory = value
		}
	}
	if directory == "" {
		t.Fatal("ur's daemon has no runtime directory")
	}
	t.Setenv("XDG_RUNTIME_DIR", directory)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = cli.instance
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return app
}
