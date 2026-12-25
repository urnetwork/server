//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// THR-9: Sam goes through what is left open from the console, by the arrows, Enter and Escape alone. The review's
// groups follow whose move each thread is, every choice shows what it does before it does it, and the same review is
// there with /threads and in another terminal.

package sidecare2e

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr9Bell = "door-bell"
	// the scan alone found it
	thr9BellRow = thr9Bell + ": 1 commit not pushed"
	thr9Labels  = "shelf-labels"
	thr9Map     = "old-map"
	thr9Note    = "quick-note"
	thr9Lock    = "gate-lock"

	thr9Door = "Say which door opens first"
	thr9Pond = "Say if the map needs the pond"
	thr9Sign = "Say if the old sign stays"
	thr9Hour = "Which hour suits the walk past the copper beech?"

	thr9Draft = "tidy the ledger"
)

// An age as a row begins with it.
var thr9Age = regexp.MustCompile(`^(• )?[0-9]+[mhd] · `)

// THR-9's review: two agents at work, one of which waits for an answer.
type thr9Review struct {
	*thrDesk
	app string
	web string
	// the agent whose question waits, and the one the window is on
	asking  sidecar.HarnessAgent
	walking sidecar.HarnessAgent
	console *thrConsole
	hour    *userParQuestion
}

// See the file's comment.
func TestE2eUserThr9(t *testing.T) {
	openThrSessionPath(t)
	runThrCase(t, "THR-9", "sam", []string{"marc"}, func(ctx context.Context, t testing.TB, desk *thrDesk) {
		review := openThr9Review(ctx, t, desk)
		rows := review.walk(ctx, t)
		review.sameElsewhere(ctx, t, rows)
		review.whileRunning(ctx, t, rows)
		review.confirm(ctx, t)
		review.leave(ctx, t)
		desk.closing.shows(userToolLaptop, "the ledger's window", review.console.sentWhole(), thr9Draft)
		// the agent that asked and the one the window was on
		desk.closesSigned(ctx, t, map[string]string{"a question": thr9Pond, "a waiting question": "the copper beech", "a draft": thr9Draft}, func() {
			desk.closing.registered(userToolLaptop, userToolLaptop)
			desk.keepsBundles()
		})
	})
}

// What Sam's runs left in two repositories, in the order they left it, and a question that waits for Sam now.
func openThr9Review(ctx context.Context, t testing.TB, desk *thrDesk) *thr9Review {
	t.Helper()
	// Finish runs in a session on the laptop, so Sam has Claude Code open in app
	sessions := newThrSessions(ctx, t, desk)
	self := &thr9Review{thrDesk: desk, app: desk.clone(ctx, "app", "marc"), web: desk.clone(ctx, "web")}
	desk.host.connect(ctx, desk.desk, "sam")
	desk.watchFolder(ctx)
	for _, name := range []string{thr9Bell, thr9Labels, thr9Note, thr9Lock} {
		desk.branch(ctx, self.app, name, "", map[string]string{name + ".txt": name + "\n"})
	}
	desk.branch(ctx, self.web, thr9Map, "", map[string]string{"map.txt": "the pond\n"})
	desk.run(ctx, self.app, "push", "--quiet", "origin", thr9Lock)
	desk.host.openPull(ctx, "sam/app", "sam", "Lock the garden gate", thr9Lock, "marc")

	work := func(repository string, branch string) map[string]any {
		return map[string]any{"kind": "work", "title": "Look over " + branch, "why": "Sam merges the work.", "next": "read " + branch + " and merge it",
			"where": map[string]any{"repository": repository, "branch": branch}}
	}
	question := func(repository string, title string) map[string]any {
		return map[string]any{"kind": "question", "title": title, "why": "Only Sam knows.", "next": "answer with a word", "where": map[string]any{"repository": repository}}
	}
	self.asking = desk.desk.newAgent(ctx, "warden", sidecar.AgentToolWorkPlan, sidecar.HarnessToolThreadFile, sidecar.HarnessToolAskPerson)
	file := func(prompt string, id string, threads ...map[string]any) {
		t.Helper()
		desk.desk.script(userToolPlanned(t,
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt},
				ToolCalls: due6Calls(userToolScriptedCall(t, id, sidecar.HarnessToolThreadFile, map[string]any{"threads": threads}))},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: id}, Text: []string{"Written down for you."}},
		)...)
		if filed := desk.desk.prompt(ctx, self.asking, prompt).call(t, id); filed.failed {
			t.Fatalf("thread_file answered %s", filed.text)
		}
		desk.clock.advanceTo(t, desk.clock.Now().Add(2*time.Minute))
	}
	file("Note the branches that wait.", "file-work", work(self.web, thr9Map), work(self.app, thr9Note), question("", thr9Sign))
	file("Note what I must decide.", "file-questions", question(self.app, thr9Door), question(self.web, thr9Pond))
	file("Note the labels too.", "file-labels", work(self.app, thr9Labels))
	desk.run(ctx, self.app, "merge", "--quiet", "--ff-only", thr9Note)
	desk.run(ctx, self.app, "push", "--quiet", "origin", "main")
	sign, _ := thrTitleRow(t, thrLeftOf(t, desk.desk.app), thr9Sign)
	if sign == nil {
		t.Fatalf("the question about the sign is missing\n%s", thrLeftText(thrLeftOf(t, desk.desk.app)))
	}
	thrDropInApp(t, desk.desk.app, sign.Id)
	desk.settle(ctx)
	sessions.start(ctx, t, self.app, "sam/app", true)

	const prompt = "Fix the hour of the walk."
	self.hour = &userParQuestion{header: "Hour", text: thr9Hour, choices: []string{"Nine", "Ten"}}
	desk.desk.script(
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, ToolCalls: due6Calls(self.hour.call(t, "ask"))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "ask"}, Text: []string{"The hour waits for you."}},
	)
	desk.desk.prompt(ctx, self.asking, prompt)
	self.walking = desk.desk.newAgent(ctx, "ledger", "read")
	self.console = desk.openConsole(ctx, "ledger", thrConsoleColumns)
	return self
}

// The number the console shows for what openThr9Review left.
const thr9Badge = "3 questions · 4 unmerged"

// The review, in the order Sam reads it: each group's kind, then its rows' titles.
func (self *thr9Review) want() [][]string {
	return [][]string{
		{"waiting", "Waiting on you", thr9Hour},
		// oldest by when each was opened: the scan files a branch an hour after it first saw it
		{"repository", self.app, thr9Door, "Look over " + thr9Labels, thr9BellRow},
		{"repository", self.web, thr9Pond, "Look over " + thr9Map},
		{"others", "Waiting on others", "#1: Lock the garden gate"},
		{"closed", "Recently closed", "Look over " + thr9Note},
		{"dropped", "Dropped", thr9Sign},
	}
}

// Waits until the app's review reads as want, and answers it.
func (self *thr9Review) await(ctx context.Context, t testing.TB, want [][]string) *sidecar.ThreadReview {
	t.Helper()
	return awaitThrLeft(ctx, t, self.desk.app, "the review in its groups", func(review *sidecar.ThreadReview) bool {
		return slices.EqualFunc(review.Groups, want, func(group sidecar.ThreadReviewGroup, want []string) bool {
			titles := []string{group.Kind, group.Name}
			for _, row := range group.Rows {
				titles = append(titles, row.Title)
			}
			return slices.Equal(titles, want)
		})
	})
}

// The console's rows with each one's age left out, which goes on while Sam reads.
func thr9Ageless(rows []string) []string {
	ageless := []string{}
	for _, row := range rows {
		ageless = append(ageless, thr9Age.ReplaceAllString(row, ""))
	}
	return ageless
}

// Steps 1 and 2 with a draft in the prompt: the groups, the arrows, one thread's choices, and Escape from each page,
// which leaves everything as it was. It answers the review's rows.
func (self *thr9Review) walk(ctx context.Context, t testing.TB) []string {
	t.Helper()
	review := self.await(ctx, t, self.want())
	self.console.awaitBadge(ctx, thr9Badge, false)
	self.console.write(ctx, t, thr9Draft)

	rows := self.console.rows(self.console.openReview(ctx, thr9Badge))
	listed := []string{}
	for _, group := range review.Groups {
		listed = append(listed, group.Name+" ("+string(rune('0'+len(group.Rows)))+")")
		for _, row := range group.Rows {
			parts := []string{row.Title}
			for _, part := range []string{row.Next, row.Repository, row.Branch, row.Worktree, row.Source} {
				if part != "" {
					parts = append(parts, part)
				}
			}
			listed = append(listed, strings.Join(parts, " · "))
			if row.Source == "" || row.Repository == "" && group.Kind == "repository" || row.Next == "" && group.Kind != "waiting" {
				t.Fatalf("a row says nothing of its next step, where or source\n%s", thrLeftText(review))
			}
		}
		if group.Kind == "repository" {
			listed = append(listed, "Finish all in this repository")
		}
	}
	listed = append(listed, "Finish all")
	if !slices.Equal(thr9Ageless(rows), listed) {
		t.Fatalf("the console's review shows\n%s\nand the app's review reads\n%s", strings.Join(rows, "\n"), strings.Join(listed, "\n"))
	}
	for index, row := range rows {
		title := listed[index]
		aged := strings.HasPrefix(title, "Look over ") && !strings.Contains(title, thr9Note) || strings.HasPrefix(title, thr9BellRow) || strings.HasPrefix(title, thr9Door) || strings.HasPrefix(title, thr9Pond)
		if aged && !thr9Age.MatchString(row) {
			t.Fatalf("the row %q shows no age", row)
		}
	}

	// each arrow moves one row, down the whole list and back
	for index := 1; index < len(rows); index++ {
		if row := self.console.step(ctx, userPar12Down); thr9Age.ReplaceAllString(row, "") != listed[index] {
			t.Fatalf("Down reached %q, not %q", row, listed[index])
		}
	}
	for index := len(rows) - 2; 0 <= index; index-- {
		if row := self.console.step(ctx, thrUp); thr9Age.ReplaceAllString(row, "") != listed[index] {
			t.Fatalf("Up reached %q, not %q", row, listed[index])
		}
	}

	self.look(ctx, t)
	self.console.press(t, thrClear)
	self.console.await(ctx, t, "the draft cleared", func(screen *userPar12Screen) bool { return screen.prompt() == "> " })
	return listed
}

// Opens a branch's thread from the review on screen and reads what each of its choices does, up to the row that does it,
// and leaves each with one Escape.
// Nothing changes, and the draft is still there.
func (self *thr9Review) look(ctx context.Context, t testing.TB) {
	t.Helper()
	before := thrLeftOf(t, self.desk.app).Cursor
	for index, sheet := range []struct {
		choices []string
		// what the last choice's preview says it does
		preview []string
	}{
		{},
		// nothing says yet how this repository merges, and its host takes pull requests
		{choices: []string{"Finish", "Confirm finish"}, preview: []string{"Check " + thrSessionCheck, "Push " + thr9Bell + " to origin and open a pull request into main"}},
		{choices: []string{"Drop", "Confirm drop"}, preview: []string{"Branch " + thr9Bell, "Unique commit "}},
	} {
		if 0 < index {
			self.console.openReview(ctx, thr9Badge)
		}
		self.openBell(ctx, t)
		for at, choice := range sheet.choices {
			self.console.chooseRow(ctx, choice)
			if at < len(sheet.choices)-1 {
				self.console.press(t, userPar12Enter)
			}
		}
		self.console.await(ctx, t, "what "+strings.Join(sheet.choices, ", ")+" does", func(screen *userPar12Screen) bool {
			return !slices.ContainsFunc(sheet.preview, func(line string) bool { return !screen.holds(line) })
		})
		self.escape(ctx, t)
	}
	// the branch Sam's own agent wrote down goes to the session open in its folder too
	row, _ := thrBranchRow(t, thrLeftOf(t, self.desk.app), self.app, thr9Labels)
	if row == nil {
		t.Fatalf("the branch %s is missing\n%s", thr9Labels, thrLeftText(thrLeftOf(t, self.desk.app)))
	}
	if sheet := thrFinishSheet(t, self.desk.app, &sidecar.ThreadChoice{Verb: sidecar.ThreadFinish, Id: row.Id}); sheet.Blocked != "" ||
		sheet.Plan == nil || len(sheet.Plan.Items) != 1 || sheet.Plan.Items[0].Branch != thr9Labels || sheet.Plan.Items[0].Practice != sidecar.ThreadFinishPull {
		t.Fatalf("Finish on the branch of Sam's own agent shows %+v", sheet)
	}
	if after := thrLeftOf(t, self.desk.app); after.Cursor != before {
		t.Fatalf("looking changed the review\n%s", thrLeftText(after))
	}
}

// Opens the branch's thread, whose page offers Finish and then Drop.
func (self *thr9Review) openBell(ctx context.Context, t testing.TB) {
	t.Helper()
	self.console.choose(ctx, thr9BellRow)
	self.console.press(t, userPar12Enter)
	page := self.console.await(ctx, t, "the thread", func(screen *userPar12Screen) bool { return screen.rows[1] == thr9BellRow })
	rows := self.console.rows(page)
	finish := slices.Index(rows, "Finish")
	if finish < 0 || len(rows) != finish+2 || rows[finish+1] != "Drop" ||
		slices.ContainsFunc([]string{"push " + thr9Bell, self.app, thr9Bell}, func(detail string) bool { return !slices.Contains(rows[:finish], detail) }) {
		t.Fatalf("the thread's page shows\n%s", page)
	}
}

// One Escape is back at the prompt with the draft as Sam left it.
func (self *thr9Review) escape(ctx context.Context, t testing.TB) {
	t.Helper()
	self.console.press(t, userPar12Escape)
	self.console.await(ctx, t, "the prompt with its draft", func(screen *userPar12Screen) bool { return screen.prompt() == "> "+thr9Draft })
}

// Step 3: /threads opens the same review, and ur threads in another terminal prints it with the ids.
func (self *thr9Review) sameElsewhere(ctx context.Context, t testing.TB, rows []string) {
	t.Helper()
	self.console.write(ctx, t, "/threads")
	self.console.press(t, userPar12Enter)
	if again := thr9Ageless(self.console.rows(self.console.awaitReviewTitle(ctx, thr9Badge))); !slices.Equal(again, rows) {
		t.Fatalf("/threads opens\n%s\nand the pill\n%s", strings.Join(again, "\n"), strings.Join(rows, "\n"))
	}
	self.console.escape(ctx, t)
	terminal := startUserToolTerminal(t, self.desk.cli.command(ctx, self.desk.cli.executable, "threads"))
	shown, err := terminal.wait()
	if err != nil {
		t.Fatalf("ur threads: %v\n%s", err, shown)
	}
	review := self.await(ctx, t, self.want())
	if printed := thrPrinted(strings.ReplaceAll(shown, "\r\n", "\n")); !slices.Equal(printed, thrPrintedOf(review)) {
		t.Fatalf("ur threads prints\n%s\nand the app shows\n%s", shown, thrLeftText(review))
	}
}

// The keys do the same while the window's own agent works, when the pills hold Stop too.
func (self *thr9Review) whileRunning(ctx context.Context, t testing.TB, rows []string) {
	t.Helper()
	const prompt = "Read the ledger."
	held := computetest.NewScriptedStall(0)
	defer held.Release()
	self.desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: prompt}, Stall: held, Text: []string{"The ledger is in order."}})
	from := self.desk.send(ctx, self.walking, prompt)
	select {
	case <-held.Reached():
	case <-ctx.Done():
		t.Fatalf("the agent never worked: %v", ctx.Err())
	}
	self.console.await(ctx, t, "Stop among the pills", func(screen *userPar12Screen) bool { return screen.holds("[Stop]") })
	self.console.write(ctx, t, thr9Draft)
	if again := thr9Ageless(self.console.rows(self.console.openReview(ctx, thr9Badge))); !slices.Equal(again, rows) {
		t.Fatalf("while the agent works the review shows\n%s", strings.Join(again, "\n"))
	}
	self.look(ctx, t)
	self.console.press(t, thrClear)
	held.Release()
	self.desk.awaitTurn(ctx, self.walking, from)
	self.console.await(ctx, t, "an empty prompt and no Stop", func(screen *userPar12Screen) bool { return screen.prompt() == "> " && !screen.holds("[Stop]") })
}

// Enter on what the preview says does it, once.
func (self *thr9Review) confirm(ctx context.Context, t testing.TB) {
	t.Helper()
	self.console.drop(ctx, thr9Badge, thr9BellRow)
	want := self.want()
	want[1] = []string{"repository", self.app, thr9Door, "Look over " + thr9Labels}
	want[5] = []string{"dropped", "Dropped", thr9BellRow, thr9Sign}
	self.await(ctx, t, want)
	if held, err := self.git.Git(ctx, self.app, "rev-parse", "--verify", "refs/heads/"+thr9Bell); err == nil {
		t.Fatalf("the dropped branch still stands at %s", held)
	}
	self.console.escape(ctx, t)
	self.console.awaitBadge(ctx, "3 questions · 3 unmerged", false)
}

// Sam answers the question that waited, which leaves the review, and closes the window.
func (self *thr9Review) leave(ctx context.Context, t testing.TB) {
	t.Helper()
	const answered = "The walk is at nine."
	self.desk.script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: self.hour.answered(0)}, Text: []string{answered}})
	agent, run := self.asking.Id().String(), self.asking.Run().Id().String()
	encoded, err := self.desk.view.PendingQuestions(agent, run)
	pending := []*sidecar.HarnessQuestionRequest{}
	if err != nil || json.Unmarshal([]byte(encoded), &pending) != nil || len(pending) != 1 {
		t.Fatalf("the desktop app shows the questions %s: %v", encoded, err)
	}
	answer, err := json.Marshal(&sidecar.HarnessQuestionResponse{Id: pending[0].Id, Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{0}}}})
	if err != nil {
		t.Fatal(err)
	}
	// the window's own agent has worked since this one asked, so its turns are passed over
	from := self.desk.events.count()
	if err := self.desk.view.RespondQuestion(agent, run, string(answer)); err != nil {
		t.Fatal(err)
	}
	if turn := self.desk.awaitTurn(ctx, self.asking, from); turn.answer != answered {
		t.Fatalf("after Sam's answer the agent says %q", turn.answer)
	}
	self.console.awaitBadge(ctx, "2 questions · 3 unmerged", false)
	self.console.leave(ctx, t)
	self.host.checkOnlyReads("sam")
}
