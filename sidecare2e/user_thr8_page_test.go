//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// THR-8 on ur.io: the number Dana's phone shows is the one her browser shows, from the records the browser holds itself.
// It turns amber after a week there too, and stays when nothing is left. What Bot draws of it is held by ur.io's own
// tests (mmm's app-member-views.test.mjs).

package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	thr8PageRepository = "/home/dana/app"
	// ur.io's request for what is left open
	thr8PageOp = "app_threads"
)

// What ur.io's Bot gets of the review.
type thr8PageView struct {
	Questions int  `json:"questions"`
	Work      int  `json:"work"`
	Problems  int  `json:"problems"`
	Amber     bool `json:"amber"`
	Groups    []struct {
		Kind string `json:"kind"`
		Rows []struct {
			Id    string `json:"id"`
			Title string `json:"title"`
			Next  string `json:"next"`
			Amber bool   `json:"amber"`
		} `json:"rows"`
	} `json:"groups"`
}

// Each thread by its group, id, words and color, as the page shows it.
func (self *thr8PageView) rows() []string {
	rows := []string{}
	for _, group := range self.Groups {
		for _, row := range group.Rows {
			rows = append(rows, fmt.Sprintf("%s %s %s: %s %t", group.Kind, row.Id, row.Title, row.Next, row.Amber))
		}
	}
	return rows
}

// The same of an app's review.
func thr8PageRowsOf(review *sidecar.ThreadReview) []string {
	rows := []string{}
	for _, group := range review.Groups {
		for _, row := range group.Rows {
			rows = append(rows, fmt.Sprintf("%s %s %s: %s %t", group.Kind, row.Id, row.Title, row.Next, row.Amber))
		}
	}
	return rows
}

// See the file's comment.
func TestE2eUserThr8Page(t *testing.T) {
	run := newUserVariantRun(t, "THR-8", "default")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "THR-8", nil)
	closing.leaveOut("the model is of the phone it answers on, which costs nothing, and nothing here is bought", sidecartest.CaseCheckMoney)
	e2eTestEnv().Run(t, func(t testing.TB) { runUserThr8Page(t, run, closing) })
	run.Complete()
}

// See the file's comment.
func runUserThr8Page(t testing.TB, run *userVariantRun, closing *caseClose) {
	// the phone's Harness begins eight days ago, when its agent leaves five threads
	clock := newDueClock()
	now := clock.Now()
	clock.offset = -8*thrDay - time.Hour
	self, ctx, pageSettings := openUserSite3(t, run, closing, func(settings *userVariantSettings) {
		settings.OpenApp = openThrPhone(clock)
	})

	// the browser joins while nothing is open, and shows that too
	self.openPage(ctx, t, pageSettings)
	self.wantPageLeft(ctx, t, 0, 0, false)

	const prompt = "Write down what waits for me."
	threads := []map[string]any{}
	for _, title := range []string{thr8Hours, thr8Bunting} {
		threads = append(threads, map[string]any{"kind": "question", "title": title, "why": "Only Dana knows.", "next": "answer with a word"})
	}
	for _, branch := range []string{thr8Lamp, thr8Paint, thr8Board} {
		threads = append(threads, map[string]any{"kind": "work", "title": "Look over " + branch, "why": "Dana merges the work.", "next": "read " + branch + " and merge it",
			"where": map[string]any{"repository": thr8PageRepository, "branch": branch}})
	}
	if err := self.phone.model.Script(userToolPlanned(t,
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt},
			ToolCalls: due6Calls(userToolScriptedCall(t, "file", sidecar.HarnessToolThreadFile, map[string]any{"threads": threads}))},
		&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: "file"}, Text: []string{"Five things wait for you."}},
	)...); err != nil {
		t.Fatal(err)
	}
	agent, err := self.phone.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "fair", Model: self.phone.modelName,
		Tools: []string{sidecar.AgentToolWorkPlan, sidecar.HarnessToolThreadFile}})
	if err != nil {
		t.Fatal(err)
	}
	self.phone.prompt(ctx, t, agent, prompt)
	app := self.Phone.app
	awaitThrLeft(ctx, t, app, "five threads of today", func(review *sidecar.ThreadReview) bool {
		return review.Questions == 2 && review.Work == 3 && !review.Amber
	})
	// the page's next read of her vault is refused, or its answer lost
	disturbed := run.DisturbDevice(t, self.userVariantWorld, 0, 1, userVariantFault{Device: pageSettings.Name, Service: "evs"})
	clock.advanceTo(t, now.Add(time.Since(now)))

	// a week later the page shows the same threads, and counts down as Dana drops the questions; the branches are in a
	// folder of another device, which TestE2eUserThr8 drops there
	self.wantPageLeft(ctx, t, 2, 3, true)
	for left := 1; 0 <= left; left-- {
		review := thrLeftOf(t, app)
		row := (*sidecar.ThreadReviewRow)(nil)
		for _, title := range []string{thr8Hours, thr8Bunting} {
			if found, group := thrTitleRow(t, review, title); found != nil && group != "dropped" && row == nil {
				row = found
			}
		}
		if row == nil {
			t.Fatalf("%d questions are left and the phone lists none\n%s", left+1, thrLeftText(review))
		}
		thrDropInApp(t, app, row.Id)
		self.wantPageLeft(ctx, t, left, 3, true)
	}
	disturbed()

	capture := closing.currentCapture()
	closing.Plant(capture, "a question", "the plum bunting")
	closing.Plant(capture, "a branch", thr8Lamp)
	// the browser joins a person who has a vault already, so the device that admits it also confirms it for the vault
	self.finish(ctx, t, "sidecar_admit by laptop", "owner_confirm by laptop", "key_register by browser", "repo_create(agents) by phone", "repo_create(agent) by phone")
}

// Waits until the page shows that number and the very rows the phone shows.
func (self *userSite3) wantPageLeft(ctx context.Context, t testing.TB, questions int, work int, amber bool) {
	t.Helper()
	badge := thr8Badge(questions, work)
	want := thr8PageRowsOf(awaitThrLeft(ctx, t, self.Phone.app, badge+" on the phone", func(review *sidecar.ThreadReview) bool {
		return review.Questions == questions && review.Work == work && review.Problems == 0 && review.Amber == amber
	}))
	view, last := thr8PageView{}, ""
	if err := self.page.await(ctx, func() bool {
		reply := self.page.Request(ctx, t, "chat", thr8PageOp, nil)
		shown := struct {
			View *thr8PageView `json:"view"`
		}{}
		if last = string(reply.raw); !reply.Ok {
			return false
		}
		if reply.into(t, &shown); shown.View == nil {
			return false
		}
		view = *shown.View
		return view.Questions == questions && view.Work == work && view.Problems == 0 && view.Amber == amber && slices.Equal(view.rows(), want)
	}); err != nil {
		t.Fatalf("the page never showed %q as the phone does: %v\nthe page: %s\nthe phone: %q\n%s", badge, err, last, want, self.page.diagnosis())
	}
	self.closing.Screens().Showed("browser", "what is left open", last)
	for _, group := range view.Groups {
		for _, row := range group.Rows {
			self.closing.Screens().Says("browser", "what is left open", row.Title)
		}
	}
}
