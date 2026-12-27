//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// GATE-3: two Codex and two Claude Code sessions, OpenCode under ur gateway
// run and a token Dana pasted elsewhere share one gateway. The direct provider
// holds each answer until the case lets it go, so every overlap is certain.
package sidecare2e

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userGateBurstPrompt = "List the files that changed since Friday."
	userGateNextPrompt  = "Name the oldest of those files."

	// How much of its token's hour OpenCode's runner is given first.
	userGateRunnerHourLeft = 15 * time.Second
	// What an earlier agent of Dana's wrote down from her calendar.
	userGateCalendarNote = "Tuesday at seven: the quartet rehearses the second arrangement."
)

// Signs the world's next policy with change over its first, before any device reads one.
func signUserGatePolicy(t testing.TB, world *directComputeWorld, change func(policy *sidecar.ComputePolicy)) {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(world.policy.Version + 1)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	change(policy)
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	world.tickets.Publish(signed)
	world.tickets.Sit(batch)
	world.policy = signed
}

// One of the programs that share the gateway in GATE-3, and what it was answered.
type userGateSession struct {
	name    string
	harness string
	// Sends prompt, not waiting for the answer.
	start func(prompt string) *userGateHarnessWait
	read  func(reply *userGateHarnessReply) *userGateResponseAnswer

	answers []*userGateResponseAnswer
	// How many of the first answers were under way when the broker restarted.
	restartCount int
}

// Gives every direct model the same window. An open call reserves its provider's costliest worst case in its agent's day,
// so beside a model of a million-token window three open calls of one harness would hold its whole starting budget.
func narrowUserGateWindows(answer *protocol.InferCatalogAnswer) {
	for _, model := range answer.Models {
		if model.Kind == protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_DIRECT {
			model.ContextWindow = userGateWindow
		}
	}
}

// The answers one prompt gets from the provider, each held until release and different from every other.
type userGateBurst struct {
	t       testing.TB
	reached chan struct{}
	stalls  []*computetest.ScriptedStall
	taken   int
}

// Scripts count answers that all wait, so that the calls are open at the same time.
func newUserGateBurst(t testing.TB, desk *userGateDesk, prompt string, count int) *userGateBurst {
	t.Helper()
	burst := &userGateBurst{t: t, reached: make(chan struct{}, count)}
	turns := []*computetest.FakeInferenceTurn{}
	desk.burstCount++
	for index := range count {
		stall := computetest.NewScriptedStall(1)
		t.Cleanup(stall.Release)
		turn := userGateDirectTurn(prompt, "Answer ", fmt.Sprintf("%d of burst %d.", index+1, desk.burstCount))
		turn.Stall = stall
		burst.stalls = append(burst.stalls, stall)
		turns = append(turns, turn)
		go func() {
			select {
			case <-stall.Reached():
				burst.reached <- struct{}{}
			case <-desk.ctx.Done():
			}
		}()
	}
	desk.world.provider.Script(turns...)
	return burst
}

// Waits until one answer for each of calls is under way at once.
func (self *userGateBurst) awaitTaken(ctx context.Context, calls ...*userGateHarnessWait) {
	self.t.Helper()
	for self.taken < len(calls) {
		awaitUserGateTaken(self.t, ctx, self.reached, fmt.Sprintf("identical request %d of %d to reach the provider", self.taken+1, len(calls)), calls...)
		self.taken++
	}
}

// Lets every held answer go.
func (self *userGateBurst) release() {
	for _, stall := range self.stalls {
		stall.Release()
	}
}

// Sends order with key from the test's own process to a port that serves another program.
func userGateOutsideCall(t testing.TB, ctx context.Context, baseUrl, key string, order *userGateHarnessOrder) *userGateHarnessReply {
	t.Helper()
	process := &userGateHarnessProcess{name: "script", config: &userGateHarnessConfig{baseUrl: baseUrl},
		client: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}}
	sent := *order
	sent.Token = key
	reply := process.run(ctx, &sent)
	if reply.Error != "" {
		t.Fatalf("another program's call: %s", reply.Error)
	}
	return reply
}

// Codex two reads over MCP a file an earlier agent wrote from Dana's calendar, whose limited-use mark the file carries to
// its run. From then on the run reaches only local models and those the policy lists, and so does the pasted token,
// which may be any live run's; Codex one's own run is untouched. Answers how many paid calls it made.
func checkUserGateLimitedUse(t testing.TB, desk *userGateDesk, harnesses map[string]*userGateHarness, sessions []*userGateSession,
	order func(prompt string) *userGateHarnessOrder) int {
	t.Helper()
	const prompt = "Work from the calendar's words."
	laptop := desk.laptop.device.Sidecar()
	repo, err := laptop.EvsClient().CreateRepo(desk.ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Confirmed: true})
	if err != nil {
		t.Fatal(err)
	}
	const path = "calendar.md"
	if _, err := repo.Write(desk.ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(userGateCalendarNote),
		Size: int64(len(userGateCalendarNote)), LimitedUse: true}); err != nil {
		t.Fatal(err)
	}
	desk.files = append(desk.files, &caseRepoFile{repo: repo, path: path, versions: []*caseFileWrite{{deviceName: "laptop", byteCount: len(userGateCalendarNote)}}})
	run := desk.recordedRun(sessions[1].answers[0].id)
	runs, err := laptop.Runs()
	if err != nil {
		t.Fatal(err)
	}
	if marks, err := runs.Marks(run); err != nil || len(marks) != 0 {
		t.Fatalf("Codex two's run is marked %v before it read anything: %v", marks, err)
	}
	read := harnesses["codex two"].mcp(readUserGateCodexMcp(t, desk.cli), "evs_read", fmt.Sprintf(`{"repo":%q,"path":%q}`, repo.RepoId(), path))
	if read.Status != http.StatusOK || !strings.Contains(read.Body, userGateCalendarNote) {
		t.Fatalf("Codex two's read of the calendar's words came to HTTP %d: %s", read.Status, read.Body)
	}
	if marks, err := runs.Marks(run); err != nil || !slices.Equal(marks, []string{sidecar.RunMarkLimitedUse}) {
		t.Fatalf("Codex two's run is marked %v after its read: %v", marks, err)
	}
	for _, session := range []*userGateSession{sessions[1], sessions[4]} {
		session.start(prompt).reply().refused(t, http.StatusForbidden, string(sidecar.InferErrorServiceModel))
	}
	if err := desk.local.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt}, Text: []string{"Kept on the laptop."},
		Usage: &sidecar.InferUsage{InputTokens: 12, OutputTokens: 4}}); err != nil {
		t.Fatal(err)
	}
	local := harnesses["codex two"].call(&userGateHarnessOrder{Path: "/v1/responses", Body: (&userGateResponse{model: userGateLocalModel, prompt: prompt}).body(t)}).response(t)
	if local.text != "Kept on the laptop." {
		t.Fatalf("the marked run's local model answered %q", local.text)
	}
	burst := newUserGateBurst(t, desk, prompt, 2)
	burst.release()
	listed := harnesses["codex two"].call(&userGateHarnessOrder{Path: "/v1/responses", Body: (&userGateResponse{model: userGateLongModel, prompt: prompt}).body(t)}).response(t)
	sessions[1].answers = append(sessions[1].answers, listed)
	desk.limitedId = listed.id
	sessions[0].answers = append(sessions[0].answers, harnesses["codex one"].call(order(prompt)).response(t))
	if call := desk.recordedCall(local.id); call.body.GetRoute() != "local" || desk.recordedRun(local.id) != run {
		t.Fatalf("the marked run's local call is recorded as %v", call.body)
	}
	desk.localCount++
	return 2
}

// The run a response's record entry names.
func (self *userGateDesk) recordedRun(responseId string) sidecar.Id {
	self.t.Helper()
	runId, err := sidecar.IdFromBytes(self.recordedCall(responseId).entry.Header.Header.GetRunId())
	if err != nil {
		self.t.Fatal(err)
	}
	return runId
}

// Every answer is its own, one charge and one record entry under its session's agent; each harness session keeps one
// run, and the pasted token's run names no process and is untrusted.
func checkUserGateSessions(t testing.TB, desk *userGateDesk, sessions []*userGateSession, callCount int) {
	t.Helper()
	runs, err := desk.laptop.device.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	texts, ids, runNames := map[string]string{}, map[string]string{}, map[sidecar.Id]string{}
	spent, agentCounts := int64(0), map[sidecar.Id]int64{}
	recorded := map[string]*userGateRecordedCall{}
	calls := desk.recordedCalls()
	for _, call := range calls {
		recorded[call.body.GetRequestId()] = call
	}
	if len(calls) != callCount+desk.localCount || len(recorded) != len(calls) {
		t.Fatalf("the phone reads %d model calls of %d responses, want %d", len(calls), len(recorded), callCount+desk.localCount)
	}
	amounts := []int64{}
	for _, session := range sessions {
		for index, answer := range session.answers {
			if other := texts[answer.text]; other != "" || !strings.HasPrefix(answer.text, "Answer ") {
				t.Fatalf("%s was given %q, which %s had", session.name, answer.text, other)
			}
			if ids[answer.id] != "" {
				t.Fatalf("%s and %s hold one response", session.name, ids[answer.id])
			}
			texts[answer.text], ids[answer.id] = session.name, session.name
			call := recorded[answer.id]
			if call == nil {
				t.Fatalf("%s's response %s is not recorded", session.name, answer.id)
			}
			runId, err := sidecar.IdFromBytes(call.entry.Header.Header.GetRunId())
			if err != nil {
				t.Fatal(err)
			}
			charge := int64(userGateTurnCharge)
			if answer.id == desk.limitedId {
				charge *= 2
			}
			// a call the restarting broker had not priced within its wait is recorded without a price; the ledger has it
			reported := int64(call.body.GetReportedMicroUsd()) * 1000
			if call.body.GetRoute() != "direct" || reported != charge && (reported != 0 || session.restartCount <= index) {
				t.Fatalf("%s's call %d is recorded as %v", session.name, index+1, call.body)
			}
			if other := runNames[runId]; other != "" && other != session.name {
				t.Fatalf("%s and %s share a run", session.name, other)
			}
			runNames[runId] = session.name
			agentId, err := sidecar.IdFromBytes(call.entry.Header.Header.GetAgentId())
			if err != nil {
				t.Fatal(err)
			}
			agentCounts[agentId]++
			amounts = append(amounts, charge)
			spent += charge
		}
	}
	if len(ids) != callCount || len(runNames) != len(sessions) || len(agentCounts) != 3 {
		t.Fatalf("%d answers of %d calls stand in %d runs under %d agents", len(ids), callCount, len(runNames), len(agentCounts))
	}
	for runId, name := range runNames {
		run, err := runs.Get(runId)
		if err != nil {
			t.Fatal(err)
		}
		// what a terminal's token does belongs to no process and is read as untrusted
		if pasted := name == "pasted"; pasted != (run.ProcessId == 0) || pasted != run.Tainted {
			t.Fatalf("%s's run is kept as %+v", name, run)
		}
	}
	charges := desk.checkLedger(callCount, spent)
	charged := []int64{}
	for _, charge := range charges {
		charged = append(charged, charge.AmountNanoUsd)
	}
	slices.Sort(amounts)
	slices.Sort(charged)
	if !slices.Equal(amounts, charged) {
		t.Fatalf("the ledger's charges %v are not the record's %v", charged, amounts)
	}
	spend := desk.spendByAgent()
	if len(spend) != len(agentCounts) {
		t.Fatalf("the spend screen shows %d agents, want %d", len(spend), len(agentCounts))
	}
	for agentId, count := range agentCounts {
		if spend[agentId] == nil || spend[agentId].Count != count {
			t.Fatalf("the spend screen shows %+v for an agent of %d calls", spend[agentId], count)
		}
	}
}
