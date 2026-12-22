//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-8's TEE half: which machine the gateway sends a harness's calls to. Codex's calls name their run by the process
// that holds its key; the other harness's name nothing.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userCache8Calls = 10
	// The most draws the machine not yet measured can miss: it misses all of them once in 2^40 runs.
	userCache8Draws = 40
	// A Chat Completions harness that names no session.
	userCache8Harness = "cline"
)

// A Chat Completions harness with a key of its own, which no process of the harness holds: its calls are unbound, and
// it names no session.
type userCache8Chat struct {
	baseUrl string
	token   string
}

func newUserCache8Chat(t testing.TB, ctx context.Context, cli *userGatewayCli) *userCache8Chat {
	t.Helper()
	// the runner makes the harness's grant before it starts the harness
	if output, err := cli.command(ctx, cli.executable, "gateway", "run", userCache8Harness, "--", "/bin/true").CombinedOutput(); err != nil {
		t.Logf("ur gateway run ended as its child did: %v, %s", err, output)
	}
	status := cli.status(t, ctx)
	if !slices.ContainsFunc(status.Grants.Grants, func(view *sidecar.GatewayGrantView) bool {
		return view.Grant != nil && view.Grant.Harness == userCache8Harness
	}) {
		t.Fatalf("no grant stands for %s: %+v", userCache8Harness, status.Grants)
	}
	token, err := cli.command(ctx, cli.executable, "gateway", "token", "--harness", userCache8Harness).Output()
	if err != nil || !bytes.HasPrefix(token, []byte(sidecar.GatewayTokenPrefix)) {
		t.Fatalf("ur gateway token gave no key for %s: %v", userCache8Harness, err)
	}
	return &userCache8Chat{baseUrl: fmt.Sprintf("http://127.0.0.1:%d/v1", status.Listener.Port), token: strings.TrimSpace(string(token))}
}

// Sends the count-th request of the conversation that starts with system.
func (self *userCache8Chat) call(t testing.TB, ctx context.Context, model string, system string, count int) {
	t.Helper()
	messages := []map[string]any{{"role": "system", "content": system}, {"role": "user", "content": "Start on the harbour notes."}}
	for step := 1; step < count; step++ {
		messages = append(messages, map[string]any{"role": "assistant", "content": fmt.Sprintf("Step %d is done.", step)},
			map[string]any{"role": "user", "content": fmt.Sprintf("Go on with step %d.", step+1)})
	}
	body, err := json.Marshal(map[string]any{"model": model, "messages": messages, "tools": []any{map[string]any{"type": "function", "function": map[string]any{
		"name": "read_note", "description": "Reads one note.", "parameters": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.baseUrl+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+self.token)
	request.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || !bytes.Contains(answer, []byte("is done.")) {
		t.Fatalf("%s's call %d answered %s, %q, %v", userCache8Harness, count, response.Status, answer, err)
	}
}

// Two machines serve the TEE model. Codex's calls keep one by the run its process holds; the other harness's keep one
// by their head; a head too short to keep is drawn for on each call.
func TestE2eUserCache8(t *testing.T) {
	requireUserSdkFixture(t)
	stock := readUserCacheStockRun(t, "CACHE-8")
	transcript := userCache8Transcript(t)
	runUserCacheTeeCase(t, &userTeeWorldArgs{Instances: userTeeMachines(2), CacheLifetime: 20 * time.Minute, SharedClock: true}, func(ctx context.Context, world *userCacheTeeWorld) {
		t := world.t
		dana := world.addPerson(ctx, "dana-cache-gateway")
		router, err := dana.running.InferRouter()
		if err != nil {
			t.Fatal(err)
		}
		cli := newUserGatewayCli(t, ctx, dana.cli.executable, dana.running, router)
		installUserCache8Codex(t, ctx, cli, userTeeModel)
		codex := startUserCache8Codex(t, ctx, cli, transcript, "3f6ab3ac-84d2-4f05-a511-000000000081")
		chat := newUserCache8Chat(t, ctx, cli)

		// the machines the device has measured, and what it had after each call, shown where a draw goes wrong
		known, measured := map[string]bool{}, []string{}
		measure := func() {
			samples, err := sidecar.InferTeeFirstTokensForTest(dana.running)
			if err != nil {
				t.Fatal(err)
			}
			call := world.last()
			line := fmt.Sprintf("call %d: %s, %d bytes, held %s; the device has", len(world.seller.service.Calls()), call.InstanceId, len(call.Body), call.Ended.Sub(call.Started))
			for _, sample := range samples {
				known[sample.Target.InstanceId] = true
				line += fmt.Sprintf(" %s at %s in band %d,", sample.Latency, sample.Target.InstanceId, sample.Band)
			}
			measured = append(measured, line)
		}
		steps := map[string]int{}
		kept := map[string]*computetest.FakeTeeCall{}
		// one call of each harness's conversation, on the machine that has its prefix
		both := func() {
			for _, harness := range []string{"codex", userCache8Harness} {
				steps[harness]++
				world.answer(&computetest.FakeTeeTurn{Text: fmt.Sprintf("Step %d is done.", steps[harness])})
				if harness == "codex" {
					codex.call(t, ctx, userTeeModel)
				} else {
					chat.call(t, ctx, userTeeModel, userCache8Head, steps[harness])
				}
				measure()
				call, before := world.last(), kept[harness]
				if before != nil && call.InstanceId != before.InstanceId {
					t.Fatalf("%s's call %d went to %s, its prefix is on %s", harness, steps[harness], call.InstanceId, before.InstanceId)
				}
				if before != nil && call.Usage.CachedInputTokens+256 < before.Usage.InputTokens {
					t.Fatalf("%s's call %d read %d tokens of the %d before it", harness, steps[harness], call.Usage.CachedInputTokens, before.Usage.InputTokens)
				}
				kept[harness] = call
			}
		}
		// one call whose head is under the least the model caches; the machine it drew
		draws := 0
		short := func() string {
			draws++
			world.answer(&computetest.FakeTeeTurn{Text: "Step 1 is done."})
			chat.call(t, ctx, userTeeModel, "Answer Dana in one word.", 1)
			measure()
			return world.last().InstanceId
		}

		both()
		first, other := kept["codex"].InstanceId, world.args.Instances[0].Id
		if other == first {
			other = world.args.Instances[1].Id
		}
		// Codex's machine turns slow. The device compares two machines by the first token each last gave it at a prompt's
		// length, so once it has measured both a short head draws the faster, while a kept machine stays kept. The other
		// harness may have drawn Codex's machine, which leaves the second to a short head.
		world.slow = map[string]time.Duration{first: userCacheTeeSlow}
		both()
		for len(known) < 2 {
			if draws == userCache8Draws {
				t.Fatalf("%d calls with a short head left a machine the device had not measured\n%s", draws, strings.Join(measured, "\n"))
			}
			short()
		}
		drew := func(when string, want string) {
			t.Helper()
			if got := short(); got != want {
				t.Fatalf("a call with a short head %s drew %s, and %s is the faster machine\n%s", when, got, want, strings.Join(measured, "\n"))
			}
		}
		drew("while Codex's machine is slow", other)
		world.slow = map[string]time.Duration{other: 2 * userCacheTeeSlow}
		drew("before the device knows the other slowed", other)
		both()
		drew("once it knows", first)
		world.slow = map[string]time.Duration{}
		for steps["codex"] < userCache8Calls {
			both()
		}

		pairs := dana.pairs()
		byHandle := slices.IndexFunc(pairs, func(pair *sidecar.InferTeePairForTest) bool { return pair.Conversation == "" })
		byHead := slices.IndexFunc(pairs, func(pair *sidecar.InferTeePairForTest) bool { return strings.HasPrefix(pair.Conversation, "head:") })
		if len(pairs) != 2 || byHandle < 0 || byHead < 0 {
			t.Fatalf("the device keeps %d pairs, not one for Codex's run and one for a head: %+v", len(pairs), pairs)
		}
		if pairs[byHandle].First.InstanceId != first || pairs[byHead].First.InstanceId != kept[userCache8Harness].InstanceId || pairs[byHandle].RunId == pairs[byHead].RunId {
			t.Fatalf("the kept pairs are not the calls': %+v, %+v", pairs[byHandle], pairs[byHead])
		}
		runs, err := dana.running.Runs()
		if err != nil {
			t.Fatal(err)
		}
		if run, err := runs.Get(pairs[byHandle].RunId); err != nil || run.Harness != "codex" || run.ProcessId != codex.cmd.Process.Pid {
			t.Fatalf("the kept run is not Codex's process's: %+v, %v", run, err)
		}
		codex.end(t)

		if calls, records := len(world.seller.service.Calls()), len(world.seller.service.Records().All()); calls != 2*userCache8Calls+draws || records != calls {
			t.Fatalf("%d calls reached the machines and %d were billed, %d were made", calls, records, 2*userCache8Calls+draws)
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"a prompt": "Go on with step", "a head": "Read the fixture's notes in order", "an answer": "Step 1 is done."})
		stock.finish()
	})
	stock.report(t)
}
