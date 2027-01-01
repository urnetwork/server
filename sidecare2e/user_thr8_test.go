//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-8: what Dana left open is one number, the same at every place she looks: her console, its line view, ur threads,
// the menu of her desktop, and her phone. It turns amber for what waited on her a week, and never goes away at zero.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr8Lamp  = "loft-lamp"
	thr8Paint = "gate-paint"
	thr8Board = "menu-board"

	thr8Hours   = "Should the fair open on Sunday"
	thr8Bunting = "Which hall gets the plum bunting"
)

// Every review an app's listener was given, the newest last.
type thr8Listener struct {
	stateLock sync.Mutex
	last      *sidecar.ThreadReview
}

// See sdk.SidecarThreadsListener.
func (self *thr8Listener) OnChange(reviewJson string) {
	review := &sidecar.ThreadReview{}
	if reviewJson == "" || json.Unmarshal([]byte(reviewJson), review) != nil {
		// what the app then shows is no count
		review = nil
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.last = review
}

// The last review that was heard.
func (self *thr8Listener) review() *sidecar.ThreadReview {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.last
}

// The places Dana reads the number at.
type thr8Places struct {
	*thrDesk
	app     string
	agent   sidecar.HarnessAgent
	console *thrConsole
	line    *userToolTerminal
	menu    *sdk.NetworkMenuViewController
	told    *thr8Listener
	// the badge the line view printed last
	printed string
}

// See the file's comment.
func TestE2eUserThr8(t *testing.T) {
	runThrCase(t, "THR-8", "dana", []string{"marc"}, func(ctx context.Context, t testing.TB, desk *thrDesk) {
		places := openThr8Places(ctx, t, desk)
		places.countAndColor(ctx, t)
		places.question(ctx, t)
		places.reviewAnswered(ctx, t)
		places.commitClears(ctx, t)
		places.dropAll(ctx, t)
		places.leave(ctx, t)
		// the agent at work and the line view's
		desk.closesSigned(ctx, t, map[string]string{"a question": "the plum bunting", "a branch": thr8Lamp, "a pull request's title": "Paint the garden gate"}, func() {
			desk.closing.registered(userToolLaptop, userToolLaptop)
			desk.keepsBundles()
		})
	})
}

// Two questions a run asked, a branch nobody touched for 8 days, a pull request that waits on marc for 9 and a branch
// of today; and every place that counts them.
func openThr8Places(ctx context.Context, t testing.TB, desk *thrDesk) *thr8Places {
	t.Helper()
	self := &thr8Places{thrDesk: desk, app: desk.clone(ctx, "app", "marc"), told: &thr8Listener{}}
	desk.host.connect(ctx, desk.desk, "dana")
	desk.watchFolder(ctx)
	desk.host.at(9*thrDay+time.Hour, func() {
		desk.branch(ctx, self.app, thr8Paint, "", map[string]string{"gate.txt": "two coats\n"})
		desk.run(ctx, self.app, "push", "--quiet", "origin", thr8Paint)
		desk.host.openPull(ctx, "dana/app", "dana", "Paint the garden gate", thr8Paint, "marc")
	})
	desk.host.at(8*thrDay+time.Hour, func() { desk.branch(ctx, self.app, thr8Lamp, "", map[string]string{"lamp.txt": "above the stairs\n"}) })
	desk.branch(ctx, self.app, thr8Board, "", map[string]string{"board.txt": "soup\n"})

	const prompt = "Plan the fair and write down what I must decide."
	self.agent = desk.desk.newAgent(ctx, "fair", sidecar.AgentToolWorkPlan, sidecar.HarnessToolThreadFile, sidecar.HarnessToolAskPerson)
	desk.desk.script(userToolPlanned(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt}, ToolCalls: due6Calls(userToolScriptedCall(t, "file", sidecar.HarnessToolThreadFile, map[string]any{
			"threads": []map[string]any{
				{"kind": "question", "title": thr8Hours, "why": "The permit names both days.", "next": "pick a day"},
				{"kind": "question", "title": thr8Bunting, "why": "There is one roll.", "next": "pick a hall"},
			}}))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "file"}, Text: []string{"Two questions wait for you."}},
	)...)
	desk.desk.prompt(ctx, self.agent, prompt)
	desk.settle(ctx)

	self.console = desk.openConsole(ctx, "fair", thrConsoleColumns)
	self.line = startUserToolTerminal(t, desk.desk.cli.command(ctx, desk.desk.cli.executable, "harness", "--plain", "--agent", "notes", "--model", computetest.ScriptedModelDefaultName))
	self.menu = desk.phone.device.GetApi().OpenNetworkMenuViewControllerWithSidecar(desk.desk.app)
	t.Cleanup(self.menu.Close)
	self.menu.MenuOpened()
	listening := desk.phone.app.Threads().AddListener(self.told)
	t.Cleanup(listening.Close)
	return self
}

// The number in words.
func thr8Badge(questions int, work int) string {
	switch {
	case questions+work == 0:
		return "Nothing left behind"
	case questions == 1:
		return fmt.Sprintf("1 question · %d unmerged", work)
	}
	return fmt.Sprintf("%d questions · %d unmerged", questions, work)
}

// Waits until every place shows the same number, amber or not, and checks that showing it asked the host for nothing.
func (self *thr8Places) want(ctx context.Context, t testing.TB, questions int, work int, amber bool) {
	t.Helper()
	badge := thr8Badge(questions, work)
	holds := func(review *sidecar.ThreadReview) bool {
		return review != nil && review.Questions == questions && review.Work == work && review.Problems == 0 && review.Amber == amber
	}
	before := len(self.host.connectionRequests(self.login))
	if err := flushCaseRecord(ctx, self.desk.record); err != nil {
		t.Fatal(err)
	}
	self.console.awaitBadge(ctx, badge, amber)
	if self.printed != badge {
		self.line.expect(badge)
		self.printed = badge
	}
	review := awaitThrLeft(ctx, t, self.desk.app, badge+" at the desk", holds)
	awaitThrLeft(ctx, t, self.phone.app, badge+" on the phone", holds)
	awaitPassiveVaultT3(t, ctx, badge+" told to the phone's app", func(context.Context) (bool, error) { return holds(self.told.review()), nil })
	awaitPassiveVaultT3(t, ctx, badge+" in the desktop's menu", func(context.Context) (bool, error) {
		shown := self.menu.GetSnapshot()
		return shown.ThreadsState == sdk.NetworkMenuThreadsReady && shown.ThreadQuestions == questions && shown.ThreadWork == work &&
			shown.ThreadProblems == 0 && shown.ThreadAmber == amber, nil
	})
	if printed := self.desk.mustRun(ctx, "threads"); !slices.Equal(thrPrinted(printed), thrPrintedOf(review)) {
		t.Fatalf("ur threads prints\n%s\nand the app shows\n%s", printed, thrLeftText(review))
	}
	counted := 0
	for _, group := range review.Groups {
		if group.Kind != "closed" && group.Kind != "dropped" {
			counted += len(group.Rows)
		}
	}
	if counted != questions+work {
		t.Fatalf("the number says %d and %d and the review lists %d\n%s", questions, work, counted, thrLeftText(review))
	}
	if after := len(self.host.connectionRequests(self.login)); after != before {
		t.Fatalf("showing the number asked the git host %d times", after-before)
	}
}

// Steps 1, 2 and 4: the number is amber for the branch that waited 8 days, never for the pull request that waits on
// marc, and the narrowest window shows its total.
func (self *thr8Places) countAndColor(ctx context.Context, t testing.TB) {
	t.Helper()
	self.want(ctx, t, 2, 3, true)
	review := thrLeftOf(t, self.desk.app)
	lamp, _ := thrBranchRow(t, review, self.app, thr8Lamp)
	paint, waits := thrBranchRow(t, review, self.app, thr8Paint)
	board, _ := thrBranchRow(t, review, self.app, thr8Board)
	if age := time.Duration(lamp.AgeMillis) * time.Millisecond; !lamp.Amber || age < 8*thrDay || 8*thrDay+6*time.Hour < age || lamp.WaitsOn != "person" {
		t.Fatalf("the branch of 8 days ago reads\n%s", thrLeftText(review))
	}
	if waits != "others" || paint.WaitsOn != "reviewer" || paint.Amber || paint.AgeMillis != 0 {
		t.Fatalf("the pull request marc is to review reads\n%s", thrLeftText(review))
	}
	if board.Amber {
		t.Fatalf("a branch of today is amber\n%s", thrLeftText(review))
	}

	badge := thr8Badge(2, 3)
	// the pill, the work line and the hints all go on after the name; the welcome's row, which says where a yes waits, ends with it
	if screen := self.console.awaitBadge(ctx, badge, true); screen.holds("Needs you ") {
		t.Fatalf("Needs you shows with nothing waiting now\n%s", screen)
	}
	shown := self.console.openReview(ctx, badge)
	rows := self.console.rows(shown)
	aged := slices.IndexFunc(rows, func(row string) bool { return strings.HasPrefix(row, "• 8d · "+thr8Lamp+": ") })
	others := slices.Index(rows, "Waiting on others (1)")
	if aged < 0 || others < aged || len(rows) <= others+1 || !strings.HasPrefix(rows[others+1], "#1: Paint the garden gate · ") {
		t.Fatalf("the console's review shows\n%s", shown)
	}
	if painted := self.console.painted(); !strings.Contains(painted, thrAmber+"8d\x1b[0m") || strings.Count(painted, thrAmber) != 2 {
		t.Fatalf("the console colors more or less than the number and one age: %q", painted)
	}
	self.console.escape(ctx, t)

	self.console.resize(44)
	self.console.awaitBadge(ctx, "5 open", true)
	self.console.resize(thrConsoleColumns)
	self.console.awaitBadge(ctx, badge, true)
}

// Needs you shows among the pills while a question waits now, which the number counts too, and goes once Dana answers it.
func (self *thr8Places) question(ctx context.Context, t testing.TB) {
	t.Helper()
	const prompt = "Set the price of the soup."
	price := &userParQuestion{header: "Price", text: "What does the soup cost?", choices: []string{"Three", "Four"}}
	self.desk.script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, ToolCalls: due6Calls(price.call(t, "ask"))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "ask"}, Text: []string{"The price waits for your answer."}},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: price.answered(0)}, Text: []string{"The soup costs three."}},
	)
	turn := self.desk.prompt(ctx, self.agent, prompt)
	self.want(ctx, t, 3, 3, true)
	self.console.await(ctx, t, "Needs you 1", func(screen *userPar12Screen) bool { return strings.Contains(screen.rows[userPar12Rows], "Needs you 1") })

	agent, run := self.agent.Id().String(), self.agent.Run().Id().String()
	encoded, err := self.desk.view.PendingQuestions(agent, run)
	if err != nil {
		t.Fatal(err)
	}
	pending := []*sidecar.HarnessQuestionRequest{}
	if err := json.Unmarshal([]byte(encoded), &pending); err != nil || len(pending) != 1 {
		t.Fatalf("the desktop app shows the questions %s: %v", encoded, err)
	}
	answer, err := json.Marshal(&sidecar.HarnessQuestionResponse{Id: pending[0].Id, Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{0}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := self.desk.view.RespondQuestion(agent, run, string(answer)); err != nil {
		t.Fatal(err)
	}
	self.desk.awaitTurn(ctx, self.agent, turn.next)
	self.want(ctx, t, 2, 3, true)
	self.console.await(ctx, t, "no Needs you", func(screen *userPar12Screen) bool {
		return !strings.Contains(screen.rows[userPar12Rows], "Needs you") && screen.prompt() == "> "
	})
}

// The case's Also: once marc asks for a change the pull request waits on Dana, its age counted from then.
func (self *thr8Places) reviewAnswered(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.host.ReviewPull("dana/app", 1, "marc", computetest.FakeGitReviewChangesRequested, "One coat is enough."); err != nil {
		t.Fatal(err)
	}
	self.sweep(ctx, sidecar.DefaultThreadSettings().FolderInterval+time.Second)
	review := awaitThrLeft(ctx, t, self.desk.app, "the pull request back with Dana", func(review *sidecar.ThreadReview) bool {
		row, group := thrBranchRow(t, review, self.app, thr8Paint)
		return row != nil && group == "repository"
	})
	if row, _ := thrBranchRow(t, review, self.app, thr8Paint); row.WaitsOn != "person" || row.Next != "answer the review" || row.Amber ||
		row.AgeMillis <= 0 || (6*time.Hour).Milliseconds() < row.AgeMillis {
		t.Fatalf("the pull request marc answered reads\n%s", thrLeftText(review))
	}
	self.want(ctx, t, 2, 3, true)
}

// Step 2's end: a new commit on the branch starts its age again.
func (self *thr8Places) commitClears(ctx context.Context, t testing.TB) {
	t.Helper()
	self.commit(ctx, self.app, thr8Lamp, map[string]string{"lamp.txt": "above the stairs, and dimmed\n"})
	self.sweep(ctx, sidecar.DefaultThreadSettings().FolderInterval+time.Second)
	self.want(ctx, t, 2, 3, false)
	review := thrLeftOf(t, self.desk.app)
	if row, _ := thrBranchRow(t, review, self.app, thr8Lamp); row.Amber || (6*time.Hour).Milliseconds() < row.AgeMillis {
		t.Fatalf("a new commit left the branch's age\n%s", thrLeftText(review))
	}
}

// Step 3: Dana drops them one at a time, each at another place, and every place counts it out.
func (self *thr8Places) dropAll(ctx context.Context, t testing.TB) {
	t.Helper()
	review := thrLeftOf(t, self.desk.app)
	id := func(row *sidecar.ThreadReviewRow, _ string) string {
		t.Helper()
		if row == nil {
			t.Fatalf("a thread is missing\n%s", thrLeftText(review))
		}
		return row.Id
	}
	thrDropInApp(t, self.phone.app, id(thrTitleRow(t, review, thr8Hours)))
	self.want(ctx, t, 1, 3, false)
	self.dropAtTerminal(ctx, id(thrTitleRow(t, review, thr8Bunting)))
	self.want(ctx, t, 0, 3, false)
	self.dropAtTerminal(ctx, id(thrBranchRow(t, review, self.app, thr8Paint)))
	self.want(ctx, t, 0, 2, false)
	thrDropInApp(t, self.desk.app, id(thrBranchRow(t, review, self.app, thr8Lamp)))
	self.want(ctx, t, 0, 1, false)
	self.console.drop(ctx, thr8Badge(0, 1), thr8Board+": ")
	// while the review is open its pill is the one in focus
	self.console.escape(ctx, t)
	self.want(ctx, t, 0, 0, false)

	// it stays, and the next sweep brings none of them back
	self.sweep(ctx, sidecar.DefaultThreadSettings().FolderInterval+time.Second)
	self.sweep(ctx, sidecar.DefaultThreadSettings().FolderStable+time.Second)
	self.want(ctx, t, 0, 0, false)
	printed := self.desk.mustRun(ctx, "threads")
	headings := slices.DeleteFunc(strings.Split(strings.TrimSpace(printed), "\n"), func(line string) bool { return strings.HasPrefix(line, " ") })
	// the one she answered, and the five she dropped
	if !slices.Equal(headings, []string{"Nothing left behind", "Recently closed (1)", "Dropped (5)"}) {
		t.Fatalf("ur threads prints\n%s", printed)
	}
	self.host.checkOnlyReads("dana")
}

// Dana closes her windows. Neither ends the agent it showed.
func (self *thr8Places) leave(ctx context.Context, t testing.TB) {
	t.Helper()
	self.console.leave(ctx, t)
	self.line.answer("/quit")
	if screen, err := self.line.wait(); err != nil {
		t.Fatalf("leave the line view: %v\n%s", err, screen)
	}
	self.menu.MenuClosed()
	const prompt = "Is anything left?"
	self.desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, Text: []string{"Nothing is left open."}})
	self.desk.prompt(ctx, self.agent, prompt)
}
