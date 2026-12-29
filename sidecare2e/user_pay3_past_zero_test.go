//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-3's work past zero: with the balance spent, the account suspended and so her hosted store read-only, Dana's agent on
// the local model still reads a file of the laptop, her mail and a web page, and her hourly program still runs. Their web
// searches and her terminal's are refused by name with nothing paid. The top-up serves the next ones and lets the store
// take what the laptop held back.

package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPay3NotesFile   = "shelf-notes.txt"
	userPay3Notes       = "The lantern oil stands on the lowest shelf."
	userPay3Letter      = "The spare wicks arrive with the morning ferry."
	userPay3RanOut      = "web search: " + sidecar.WebSearchCodeInsufficientQuota + ": the compute balance ran out"
	userPay3ZeroAnswer  = "I read the notes, the letter and the guide. Search is out of credit."
	userPay3TopUpDollar = 5
)

// See the file's comment.
func TestE2eUserPay3PastZero(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Mail, settings.Timeout, settings.Close = "dana-past-zero", true, 8*time.Minute, "PAY-3"
	settings.ConfigureWorld = func(world *WorldSettings) {
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		// what she stored counts within a second, not at some point of the case, so past zero her store is read-only
		world.EvsUsageWindow = userTierStorageUsageWindow
	}
	clock := newParClock()
	settings.ConfigureComputer = userPay3ScheduleClock(clock)
	runUserToolSearchWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch) {
		desk, computer, networkId := world.desk, world.network.Owner(), world.network.NetworkId
		addUserTool2Sites(world.public)
		// The rules that opened her mail replaced her network's first ones, which let each member search.
		grants := append(defaultWorldSmokeSettings().Mail.AclGrants, `{ "src": ["autogroup:member"], "dst": ["compute:search"], "allow": ["query"] }`)
		if _, err := world.SaveAclPolicy(ctx, world.network, computer, worldAclPolicy(grants...)); err != nil {
			t.Fatalf("grant the members' searches: %v", err)
		}
		world.awaitApiProjection(ctx, computer)
		search.open(ctx, world)
		// What her plan includes with us needs no credit, whatever her account's state is (owner decision 1341), and she stores
		// far less than that here: with nothing included, all of it is above, as a longer history of hers would be. She has
		// credit by now: before that, evs may count her store as unpaid and refuse what she accepts, until it reads again.
		defer model.Testing_SetNetworkStorageIncluded(0, 0)()
		requireState := func(state sidecar.ComputeAccountState, balance int64) {
			t.Helper()
			shown := &sidecar.ComputeBalance{}
			body, err := desk.app.Compute().Balance()
			if err != nil || json.Unmarshal([]byte(body), shown) != nil || shown.State != state || shown.BalanceNanoUsd != balance || shown.HeldNanoUsd != 0 {
				t.Fatalf("the desktop app shows %s, %v, want %s with %s", body, err, state, sidecar.ComputeMoneyText(balance))
			}
		}

		// What a suspended account stores above its plan's own is read-only until a top-up (DESIGN-COMPUTE §48.11), from
		// evs's next read of who may add nothing.
		awaitStore := func(readOnly bool) {
			t.Helper()
			storeCtx, cancel := context.WithTimeout(ctx, userToolTurnTimeout)
			defer cancel()
			if err := worldAwaitEvsUsage(storeCtx, world.evsUsage, func() bool {
				refusal, _ := world.evsUsage.StorageRefusal(connect.Id(networkId))
				return (refusal != nil) == readOnly
			}); err != nil {
				t.Fatalf("evs did not read that the store's being read-only is %t: %v", readOnly, err)
			}
		}

		// While there is credit she gets the letter, starts the agent, and keeps the hourly program, which runs once: each
		// is new in her store.
		letterId := world.mail.deliver(ctx, t, &userToolLetter{From: "stores@ferry.example", Subject: "Your order", Body: userPay3Letter})
		agent := desk.newAgent(ctx, "lantern-keeper", "read", sidecar.HarnessToolMailList, sidecar.HarnessToolMailRead,
			sidecar.WebFetchToolName, sidecar.WebSearchToolName)
		// Dana puts her notes in the agent's own folder.
		folder := checkUserBotFileWorkspace(t, desk.harness.WorkspaceParentForTest(), true)
		if err := os.WriteFile(filepath.Join(folder, userPay3NotesFile), []byte(userPay3Notes+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		hourly := scheduleUserPay3Hourly(ctx, t, world, clock, userTool2Host)
		scheduled := hourly.runNext(ctx, userTool2Fetch(t, nil, "hourly-before", userTool2Origin+userTool2Guide).ToolCalls[0],
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "hourly-before"}, Text: []string{userPay3HourlyBefore}})
		if guide := scheduled.call(t, "hourly-before"); guide.failed || !strings.Contains(guide.text, "guided walk") || scheduled.answer != userPay3HourlyBefore {
			t.Fatalf("the hourly program read %q before zero and answered %q", guide.text, scheduled.answer)
		}

		// The day's work on both computers, each inside its own $20 a day, spends every credit. No enclave runs, so the
		// account has no hour of grace.
		day := world.settings.DefaultDeviceDayNanoUsd
		world.settleInference(ctx, world.network.Clients[1], day)
		world.settleInference(ctx, computer, userTool1Credits*computeLedgerCredit-day)
		world.reviewSuspensions(ctx)
		requireState(sidecar.ComputeAccountStateSuspended, 0)
		run.at(0, func() {
			world.restartBlock(worldBlockComputeLedger)
			search.awaitCaller(ctx, computer)
		})
		awaitStore(true)

		ask := "Read " + userPay3NotesFile + ", my newest letter and " + userTool2Origin + userTool2Guide + ", then search for the lighting hour."
		next := func(match *computetest.ScriptedMatch, id string, tool string, args map[string]any) *computetest.ScriptedTurn {
			return userTool3Turn(match, userToolScriptedCall(t, id, tool, args))
		}
		desk.script(
			next(&computetest.ScriptedMatch{UserText: ask}, "notes", "read", map[string]any{"path": userPay3NotesFile}),
			next(&computetest.ScriptedMatch{ToolCallId: "notes", ToolResultText: userPay3Notes}, "inbox", sidecar.HarnessToolMailList, map[string]any{"unread": true}),
			next(&computetest.ScriptedMatch{ToolCallId: "inbox", ToolResultText: "Your order"}, "letter", sidecar.HarnessToolMailRead, map[string]any{"id": letterId}),
			userTool2Fetch(t, &computetest.ScriptedMatch{ToolCallId: "letter", ToolResultText: userPay3Letter}, "guide", userTool2Origin+userTool2Guide),
			next(&computetest.ScriptedMatch{ToolCallId: "guide", ToolResultText: "guided walk"}, "search", sidecar.WebSearchToolName,
				map[string]any{"objective": userTool1Objective, "queries": []string{userTool1Query}}),
			userTool4Answered("search", userPay3RanOut, userPay3ZeroAnswer),
		)
		// The answer to a task that names a file is graded on the same local model.
		dueGrade(t, desk.model.ScriptedModel, computetest.ScriptedModelDefaultName, userPay3ZeroAnswer, userPay3Notes)
		turn := desk.prompt(ctx, agent, ask)
		if turn.answer != userPay3ZeroAnswer || len(turn.parked) != 0 {
			t.Fatalf("the agent on the local model answered %q with %d parked calls", turn.answer, len(turn.parked))
		}
		for _, id := range []string{"notes", "inbox", "letter", "guide"} {
			if call := turn.call(t, id); call.failed {
				t.Fatalf("%s failed past zero: %s", id, call.text)
			}
		}
		if refused := turn.call(t, "search"); !refused.failed || !strings.Contains(refused.text, userPay3RanOut) {
			t.Fatalf("the search past zero shows %q", refused.text)
		}
		userTool1RefusedTerminal(ctx, t, desk, userPay3RanOut)

		// Her hourly program runs with nobody at it: its search is refused as the agent's was, and it reads the guide.
		searches := map[string]any{"objective": userTool1Objective, "queries": []string{userTool1Query}}
		scheduled = hourly.runNext(ctx, userToolScriptedCall(t, "hourly-search", sidecar.WebSearchToolName, searches),
			userTool2Fetch(t, &computetest.ScriptedMatch{AfterToolCallId: "hourly-search"}, "hourly-guide", userTool2Origin+userTool2Guide),
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "hourly-guide"}, Text: []string{userPay3HourlyAnswer}})
		if refused := scheduled.call(t, "hourly-search"); !refused.failed || !strings.Contains(refused.text, userPay3RanOut) {
			t.Fatalf("the hourly program's search past zero shows %q", refused.text)
		}
		if guide := scheduled.call(t, "hourly-guide"); guide.failed || !strings.Contains(guide.text, "guided walk") || scheduled.answer != userPay3HourlyAnswer {
			t.Fatalf("the hourly program read %q past zero and answered %q", guide.text, scheduled.answer)
		}
		if printed := desk.mustRun(ctx, "compute", "status"); !strings.Contains(printed, string(sidecar.ComputeAccountStateSuspended)) {
			t.Fatalf("ur compute status does not say the account is suspended:\n%s", printed)
		}
		counts, err := search.issued(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if settled := len(search.parallel.Settlements()); counts.issued != 0 || settled != 0 {
			t.Fatalf("a refused search was signed %d times and paid %d times", counts.issued, settled)
		}
		requireState(sidecar.ComputeAccountStateSuspended, 0)

		// The top-up serves the same agent's next search and the program's next run's, each charged once.
		const topUp = userPay3TopUpDollar * computeLedgerCredit
		credited, err := computeledger.ComputeCreditLot(world.env, ctx, world.settings, &computeledger.ComputeCreditRequest{
			NetworkId: networkId, Kind: computemodel.ComputeLotKindPurchase, Market: computemodel.ComputeMarketStripe,
			MarketRef: "pi_past_zero_" + networkId.String(), AmountNanoUsd: topUp,
		})
		if err != nil || !credited.Credited || !credited.Projected {
			t.Fatalf("Dana's top-up: %+v, %v", credited, err)
		}
		requireState(sidecar.ComputeAccountStateActive, topUp)
		search.parallel.Script(userTool1Results(), userTool1Results())
		again := "Search for the lighting hour again."
		desk.script(userTool1Turns(t, "again", again, userTool1Excerpt, userTool1Answer)...)
		turn = desk.prompt(ctx, agent, again)
		checkUserTool1Card(t, userTool1Card(t, turn.call(t, "again")))
		scheduled = hourly.runNext(ctx, userToolScriptedCall(t, "hourly-again", sidecar.WebSearchToolName, searches),
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "hourly-again"}, Text: []string{userTool1Answer}})
		checkUserTool1Card(t, userTool1Card(t, scheduled.call(t, "hourly-again")))
		// Nothing written past zero is lost: her store is writable again, and takes what the laptop held back.
		awaitStore(false)
		if err := desk.record.Flush(ctx); err != nil {
			t.Fatalf("send what waited for the top-up: %v", err)
		}
		if settled := search.finalize(ctx, 0); settled.issued != 2 || settled.settled != 2 {
			t.Fatalf("two searches after the top-up left the authorizations %+v", settled)
		}
		search.bringLedger()
		world.bookNetworks(ctx, networkId)
		requireState(sidecar.ComputeAccountStateActive, topUp-2*userToolSearchPrice)
		private := map[string]string{
			"the prompt": ask, "the laptop's file": userPay3Notes, "the letter": userPay3Letter,
			"the query": userTool1Query, "the objective": userTool1Objective, "a result": userTool1Excerpt,
			"the agent's answer": userPay3ZeroAnswer, "the program's task": userPay3HourlyTask, "the program's answer": userPay3HourlyAnswer,
		}
		search.requirePrivate(ctx, world, private)

		// Both computers' day spent the first credits, and each search after the top-up cost its price once.
		closing, name := world.closing, world.network.Name
		for kind, value := range private {
			switch kind {
			case "the program's task", "the program's answer":
				closing.plantUnshown(kind, value, "her hourly program runs with nobody at it, and no app or terminal of hers opens its runs here")
			default:
				closing.plant(map[string]string{kind: value})
			}
		}
		ledger := closing.caseClose.computeLedger(world.network.T3Network)
		ledger.Moves("credits "+name, name, userTool1Credits*computeLedgerCredit+topUp)
		ledger.Moves("inference "+name, name, -userTool1Credits*computeLedgerCredit)
		ledger.Moves("web_search "+name, name, -2*userToolSearchPrice)
		closing.registered(userToolLaptop, userToolLaptop)
		closing.asksThePerson(t)
		closing.terminalSays(userPay3RanOut, string(sidecar.ComputeAccountStateSuspended))
	})
	run.qualify(t, nil, false)
}
