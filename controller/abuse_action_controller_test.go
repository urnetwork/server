package controller

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// §21's action path (abuse_action_controller.go), with a recording AbuseEffects
// and mailer and a hook at each step. The store cases need MG5's tables, so
// they run in a build with sidecar_pending; the template's render runs in both.

// Every effect it was asked for, in order. err, when set, fails each.
type testAbuseEffects struct {
	stateLock sync.Mutex
	effects   []*AbuseEffect
	err       error
}

func (self *testAbuseEffects) ApplyAbuseEffect(ctx context.Context, effect *AbuseEffect) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.err != nil {
		return self.err
	}
	self.effects = append(self.effects, effect)
	return nil
}

func (self *testAbuseEffects) applied() []*AbuseEffect {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([]*AbuseEffect{}, self.effects...)
}

// Every record it mailed, as the bytes a mailbox would hold before the seal.
type testAbuseRecordMailer struct {
	stateLock sync.Mutex
	bodies    [][]byte
}

func (self *testAbuseRecordMailer) MailAbuseRecord(ctx context.Context, record *AbuseRecord) error {
	body, err := EncodeAbuseRecord(record, testAbuseRecordMacKey)
	if err != nil {
		return err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.bodies = append(self.bodies, body)
	return nil
}

func (self *testAbuseRecordMailer) mailed() [][]byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return append([][]byte{}, self.bodies...)
}

// Installs a recording effects and mailer for the rest of the test.
func newTestAbuseDeps(t testing.TB) (*testAbuseEffects, *testAbuseRecordMailer) {
	effects := &testAbuseEffects{}
	mailer := &testAbuseRecordMailer{}
	restoreEffects := SetAbuseEffects(effects)
	restoreMailer := SetAbuseRecordMailer(mailer)
	t.Cleanup(func() {
		restoreEffects()
		restoreMailer()
	})
	return effects, mailer
}

// Skips a store case in a build that does not link MG5.
func requireAbuseTables(t *testing.T) {
	t.Helper()
	if !server.SidecarMg5Linked() {
		t.Skip("MG5 is pending: these cases run with -tags sidecar_pending")
	}
}

// A network with an admin who signs in by email, and a phishing case against
// one of its hosts.
func newTestAbuseCase(t testing.TB, ctx context.Context, barred bool) (networkId server.Id, adminUserAuth string, caseId server.Id) {
	t.Helper()
	networkId = server.NewId()
	adminUserAuth = model.Testing_CreateNetwork(ctx, networkId, "abuse-"+networkId.String()[28:], server.NewId())
	var err error
	server.Tx(ctx, func(tx server.PgTx) {
		caseId, _, err = model.OpenAbuseCaseInTx(ctx, tx, &model.AbuseCaseArgs{
			NetworkId:     &networkId,
			Category:      model.AbuseCategoryPhishing,
			Target:        model.AbuseTarget{Kind: model.AbuseTargetKindHost, Name: "shop.root.example"},
			ReporterClass: model.AbuseReporterClassWebRisk,
			JoinKind:      model.AbuseJoinKindHost,
			JoinKey:       "shop.root.example",
			Barred:        barred,
		}, server.NowUtc(), model.DefaultAbuseSettings())
	})
	if err != nil {
		t.Fatal(err)
	}
	return
}

// A machine's host kill on the case.
func testAbuseKillArgs(caseId server.Id) *model.AbuseActionArgs {
	return &model.AbuseActionArgs{
		ActionId: server.NewId(),
		CaseId:   caseId,
		Kind:     model.AbuseActionKindHostKill,
		Target:   "shop.root.example",
	}
}

// The notices owed to a network, by recipient and fields.
func testAbuseNotices(t testing.TB, ctx context.Context, networkId server.Id) (userAuths []string, templates []*AbuseActionNoticeTemplate) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT user_auth, template_json::text
			FROM account_message_outbox
			WHERE network_id = $1 AND template_name = 'abuse_action_notice'
			ORDER BY create_time, message_id
		`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var userAuth, templateJson string
				server.Raise(result.Scan(&userAuth, &templateJson))
				template := &AbuseActionNoticeTemplate{}
				server.Raise(json.Unmarshal([]byte(templateJson), template))
				userAuths = append(userAuths, userAuth)
				templates = append(templates, template)
			}
		})
	})
	return
}

// The admin events of a network, as actions.
func testAbuseAdminEvents(t testing.TB, ctx context.Context, networkId server.Id) (actions []string) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT action || ' ' || target_kind
			FROM network_admin_event
			WHERE network_id = $1
			ORDER BY seq
		`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var action string
				server.Raise(result.Scan(&action))
				actions = append(actions, action)
			}
		})
	})
	return
}

// The pass with no grace, as a minute later would run it.
func testRunAbuseActionPass(ctx context.Context) *AbuseActionPassResult {
	settings := model.DefaultAbuseSettings()
	settings.ActionPassGrace = 0
	return RetryOwedAbuseActions(ctx, server.NowUtc().Add(time.Second), model.AbuseActionCursor{}, settings)
}

// Runs ApplyAbuseAction on its own goroutine, ending that goroutine as a crash
// would at step, and waits for it to end.
func testApplyAbuseActionCrashingAt(t testing.TB, ctx context.Context, args *model.AbuseActionArgs, step string) {
	t.Helper()
	restoreHook := Testing_SetAbuseActionHook(func(hookStep string, actionId server.Id) {
		if hookStep == step && actionId == args.ActionId {
			runtime.Goexit()
		}
	})
	defer restoreHook()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := ApplyAbuseAction(ctx, args); err != nil {
			t.Error(err)
		}
	}()
	<-done
}

// The path in order: commit, effect, mail, each marked once it is done, the
// steps seen at their barriers in that order.
func TestApplyAbuseActionCommitsThenAppliesThenMails(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		effects, mailer := newTestAbuseDeps(t)
		_, _, caseId := newTestAbuseCase(t, ctx, false)
		args := testAbuseKillArgs(caseId)

		steps := []string{}
		var stepsLock sync.Mutex
		defer Testing_SetAbuseActionHook(func(step string, actionId server.Id) {
			stepsLock.Lock()
			defer stepsLock.Unlock()
			steps = append(steps, step)
		})()

		result, err := ApplyAbuseAction(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		if !result.Inserted || !result.Applied || !result.Mailed {
			t.Fatalf("result %+v", result)
		}
		want := []string{
			AbuseActionStepCommitted, AbuseActionStepEffectBefore, AbuseActionStepEffectAfter,
			AbuseActionStepMailBefore, AbuseActionStepMailAfter,
		}
		if strings.Join(steps, ",") != strings.Join(want, ",") {
			t.Fatalf("steps %v, want %v", steps, want)
		}
		action := model.GetAbuseAction(ctx, args.ActionId)
		if action.AppliedTime == nil || action.MailedTime == nil {
			t.Fatalf("the row reads %+v", action)
		}
		if got := effects.applied(); len(got) != 1 || got[0].Action.ActionId != args.ActionId || got[0].Lifted != nil || got[0].Barred {
			t.Fatalf("effects %+v", got)
		}
		bodies := mailer.mailed()
		if len(bodies) != 1 {
			t.Fatalf("%d records mailed", len(bodies))
		}
		record, err := ParseAbuseRecord(bodies[0], testAbuseRecordMacKey)
		if err != nil {
			t.Fatal(err)
		}
		if record.ActionId != args.ActionId || record.CaseId != caseId || record.Kind != model.AbuseActionKindHostKill ||
			record.Target != "shop.root.example" || record.Category != model.AbuseCategoryPhishing {
			t.Fatalf("record %+v", record)
		}
	})
}

// A crash after commit and before the effect leaves the row owed, and the pass
// runs the effect once and mails once; a pass after that does nothing.
func TestAbuseActionCrashBeforeTheEffectRerunsOnThePass(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		effects, mailer := newTestAbuseDeps(t)
		_, _, caseId := newTestAbuseCase(t, ctx, false)
		args := testAbuseKillArgs(caseId)

		testApplyAbuseActionCrashingAt(t, ctx, args, AbuseActionStepEffectBefore)
		action := model.GetAbuseAction(ctx, args.ActionId)
		if action == nil || action.AppliedTime != nil || action.MailedTime != nil {
			t.Fatalf("after the crash the row reads %+v", action)
		}
		if len(effects.applied()) != 0 || len(mailer.mailed()) != 0 {
			t.Fatal("the crash ran a step")
		}

		result := testRunAbuseActionPass(ctx)
		if result.AppliedCount != 1 || result.MailedCount != 1 || result.OwedCount != 0 {
			t.Fatalf("the pass %+v", result)
		}
		if got := effects.applied(); len(got) != 1 || got[0].Action.ActionId != args.ActionId {
			t.Fatalf("effects %+v", got)
		}
		if len(mailer.mailed()) != 1 {
			t.Fatalf("%d records mailed", len(mailer.mailed()))
		}
		if result := testRunAbuseActionPass(ctx); result.AppliedCount != 0 || result.MailedCount != 0 {
			t.Fatalf("a second pass %+v", result)
		}
		if len(effects.applied()) != 1 || len(mailer.mailed()) != 1 {
			t.Fatal("a second pass ran a step again")
		}
	})
}

// Effects that each take wait.
type testAbuseSlowEffects struct {
	testAbuseEffects
	wait time.Duration
}

func (self *testAbuseSlowEffects) ApplyAbuseEffect(ctx context.Context, effect *AbuseEffect) error {
	waitCtx, cancel := context.WithTimeout(ctx, self.wait)
	defer cancel()
	<-waitCtx.Done()
	return self.testAbuseEffects.ApplyAbuseEffect(ctx, effect)
}

// A pass whose effects take all of ActionPassMaxTime ends with the action it is
// at, whatever its batch still holds, so the ended actions get their half of
// the task; the next pass takes the rest.
func TestAbuseActionPassEndsAtItsTimeWithinABatch(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newTestAbuseDeps(t)
		settings := model.DefaultAbuseSettings()
		settings.ActionPassGrace = 0
		settings.ActionPassMaxTime = 200 * time.Millisecond
		slow := &testAbuseSlowEffects{wait: settings.ActionPassMaxTime}
		defer SetAbuseEffects(slow)()
		for range 3 {
			_, _, caseId := newTestAbuseCase(t, ctx, false)
			testApplyAbuseActionCrashingAt(t, ctx, testAbuseKillArgs(caseId), AbuseActionStepEffectBefore)
		}

		result := RetryOwedAbuseActions(ctx, server.NowUtc().Add(time.Second), model.AbuseActionCursor{}, settings)
		// none on a machine that took the pass's time to list them
		if applied := len(slow.applied()); 1 < applied || result.AppliedCount != applied {
			t.Fatalf("a pass of one effect's time ran %d: %+v", applied, result)
		}
		slow.wait = 0
		testRunAbuseActionPass(ctx)
		if applied := len(slow.applied()); applied != 3 {
			t.Fatalf("%d effects ran after the next pass", applied)
		}
	})
}

// Effects that take wait and fail for one action, as a zone's DNS provider that
// answers nothing does, and run at once for any other.
type testAbuseStuckEffects struct {
	testAbuseEffects
	stuckActionId server.Id
	wait          time.Duration
}

func (self *testAbuseStuckEffects) ApplyAbuseEffect(ctx context.Context, effect *AbuseEffect) error {
	if effect.Action.ActionId != self.stuckActionId {
		return self.testAbuseEffects.ApplyAbuseEffect(ctx, effect)
	}
	waitCtx, cancel := context.WithTimeout(ctx, self.wait)
	defer cancel()
	<-waitCtx.Done()
	return waitCtx.Err()
}

// The oldest owed action takes each pass's whole time and stays owed: the pass
// after goes on behind it, so the action behind it is still applied, and once
// nothing is left behind, the oldest one's turn comes again.
func TestAbuseActionPassGoesOnBehindASlowAction(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newTestAbuseDeps(t)
		settings := model.DefaultAbuseSettings()
		settings.ActionPassGrace = 0
		argses := []*model.AbuseActionArgs{}
		for range 2 {
			_, _, caseId := newTestAbuseCase(t, ctx, false)
			args := testAbuseKillArgs(caseId)
			testApplyAbuseActionCrashingAt(t, ctx, args, AbuseActionStepEffectBefore)
			argses = append(argses, args)
		}
		stuck := &testAbuseStuckEffects{stuckActionId: argses[0].ActionId}
		defer SetAbuseEffects(stuck)()
		pass := func(after model.AbuseActionCursor, maxTime time.Duration, wait time.Duration) *AbuseActionPassResult {
			settings.ActionPassMaxTime, stuck.wait = maxTime, wait
			return RetryOwedAbuseActions(ctx, server.NowUtc().Add(time.Second), after, settings)
		}

		// a pass with no time takes nothing, and moves nothing
		if result := pass(model.AbuseActionCursor{}, 0, 0); result.Next != (model.AbuseActionCursor{}) || result.OwedCount != 0 {
			t.Fatalf("a pass with no time: %+v", result)
		}
		// the oldest one's effect takes all of the pass's time; a machine so loaded that the pass did not reach it gets longer
		result := &AbuseActionPassResult{}
		for maxTime := time.Second; result.OwedCount == 0 && maxTime < time.Minute; maxTime *= 2 {
			result = pass(model.AbuseActionCursor{}, maxTime, maxTime)
		}
		if len(stuck.applied()) != 0 || result.OwedCount != 1 || result.Next.ActionId != argses[0].ActionId {
			t.Fatalf("the pass that the oldest action took: %+v, %d applied", result, len(stuck.applied()))
		}
		result = pass(result.Next, time.Hour, 0)
		if applied := stuck.applied(); len(applied) != 1 || applied[0].Action.ActionId != argses[1].ActionId || result.AppliedCount != 1 {
			t.Fatalf("the pass behind it: %+v, applied %+v", result, applied)
		}
		if result.Next != (model.AbuseActionCursor{}) {
			t.Fatalf("a pass that reached the end leaves the next at %+v", result.Next)
		}
		if result = pass(result.Next, time.Hour, 0); result.OwedCount != 1 || result.AppliedCount != 0 {
			t.Fatalf("the oldest action's next turn: %+v", result)
		}
	})
}

// A crash after the effect and before the mail mails once on the pass, and runs
// no second effect.
func TestAbuseActionCrashBeforeTheMailMailsOnce(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		effects, mailer := newTestAbuseDeps(t)
		_, _, caseId := newTestAbuseCase(t, ctx, false)
		args := testAbuseKillArgs(caseId)

		testApplyAbuseActionCrashingAt(t, ctx, args, AbuseActionStepMailBefore)
		action := model.GetAbuseAction(ctx, args.ActionId)
		if action.AppliedTime == nil || action.MailedTime != nil {
			t.Fatalf("after the crash the row reads %+v", action)
		}
		result := testRunAbuseActionPass(ctx)
		if result.AppliedCount != 0 || result.MailedCount != 1 {
			t.Fatalf("the pass %+v", result)
		}
		if len(effects.applied()) != 1 || len(mailer.mailed()) != 1 {
			t.Fatalf("%d effects, %d mails", len(effects.applied()), len(mailer.mailed()))
		}
	})
}

// The same action id twice is one row and one effect: the second call, a retry
// or a restore, finds the row done and does nothing.
func TestApplyAbuseActionTwiceIsOneEffect(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		effects, mailer := newTestAbuseDeps(t)
		networkId, _, caseId := newTestAbuseCase(t, ctx, false)
		args := testAbuseKillArgs(caseId)
		if _, err := ApplyAbuseAction(ctx, args); err != nil {
			t.Fatal(err)
		}
		result, err := ApplyAbuseAction(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		if result.Inserted || !result.Applied || !result.Mailed {
			t.Fatalf("the second call %+v", result)
		}
		if len(model.GetAbuseCaseActions(ctx, caseId)) != 1 || len(effects.applied()) != 1 || len(mailer.mailed()) != 1 {
			t.Fatalf("rows, effects and mails are not one each")
		}
		if userAuths, _ := testAbuseNotices(t, ctx, networkId); len(userAuths) != 1 {
			t.Fatalf("%d notices", len(userAuths))
		}
	})
}

// Each Owner and Admin is owed one notice with the category, target, case id and
// appeal link, and the network one admin event. Until TEAM-M6-02 that is the
// network's one admin.
func TestApplyAbuseActionNoticesEachOwnerAndAdmin(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newTestAbuseDeps(t)
		defer server.Testing_PushAbuseConfig("appeal_url: \"https://ur.io/abuse/appeal\"\n")()
		networkId, adminUserAuth, caseId := newTestAbuseCase(t, ctx, false)
		args := testAbuseKillArgs(caseId)
		if _, err := ApplyAbuseAction(ctx, args); err != nil {
			t.Fatal(err)
		}
		userAuths, templates := testAbuseNotices(t, ctx, networkId)
		if len(userAuths) != 1 || userAuths[0] != adminUserAuth {
			t.Fatalf("notices to %v, want one to the admin", userAuths)
		}
		template := templates[0]
		if template.CaseId != caseId.String() || template.Category != string(model.AbuseCategoryPhishing) ||
			template.Kind != string(model.AbuseActionKindHostKill) || template.Target != "shop.root.example" ||
			template.AppealUrl != "https://ur.io/abuse/appeal?case_id="+caseId.String() {
			t.Fatalf("the notice holds %+v", template)
		}
		if events := testAbuseAdminEvents(t, ctx, networkId); len(events) != 1 || events[0] != "abuse.action abuse_case" {
			t.Fatalf("admin events %v", events)
		}
	})
}

// A barred case owes no notice and no admin event, and its effect is told so,
// so it sends no hint; the deny and the off-site record still happen.
func TestApplyAbuseActionOnABarredCaseRevealsNothing(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		effects, mailer := newTestAbuseDeps(t)
		networkId, _, caseId := newTestAbuseCase(t, ctx, true)
		result, err := ApplyAbuseAction(ctx, testAbuseKillArgs(caseId))
		if err != nil {
			t.Fatal(err)
		}
		if !result.Applied || !result.Mailed {
			t.Fatalf("result %+v", result)
		}
		if userAuths, _ := testAbuseNotices(t, ctx, networkId); len(userAuths) != 0 {
			t.Fatalf("a barred case owed %d notices", len(userAuths))
		}
		if events := testAbuseAdminEvents(t, ctx, networkId); len(events) != 0 {
			t.Fatalf("a barred case wrote admin events %v", events)
		}
		if got := effects.applied(); len(got) != 1 || !got[0].Barred {
			t.Fatalf("effects %+v", got)
		}
		if len(mailer.mailed()) != 1 {
			t.Fatal("a barred case's action was not recorded off site")
		}
	})
}

// A lift goes through the case: its own row, effect, notice, admin event and
// record, the effect told what it undoes. A lift of an action the case does not
// hold is refused and writes nothing.
func TestLiftAbuseActionThroughTheCase(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		effects, mailer := newTestAbuseDeps(t)
		networkId, _, caseId := newTestAbuseCase(t, ctx, false)
		args := testAbuseKillArgs(caseId)
		if _, err := ApplyAbuseAction(ctx, args); err != nil {
			t.Fatal(err)
		}

		reviewerId := server.NewId()
		if _, err := LiftAbuseAction(ctx, &model.AbuseLiftArgs{
			ActionId:       server.NewId(),
			CaseId:         caseId,
			LiftedActionId: server.NewId(),
			ReviewState:    model.AbuseReviewStateLifted,
			ReviewerId:     &reviewerId,
		}); !errors.Is(err, model.ErrAbuseActionNotFound) {
			t.Fatalf("a lift of an unknown action: %v", err)
		}

		liftId := server.NewId()
		result, err := LiftAbuseAction(ctx, &model.AbuseLiftArgs{
			ActionId:       liftId,
			CaseId:         caseId,
			LiftedActionId: args.ActionId,
			ReviewState:    model.AbuseReviewStateLiftedWrong,
			ReviewerId:     &reviewerId,
			ReviewReason:   "not phishing",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !result.Inserted || !result.Applied || !result.Mailed || result.Action.Kind != model.AbuseActionKindLift {
			t.Fatalf("result %+v", result)
		}
		got := effects.applied()
		if len(got) != 2 || got[1].Action.ActionId != liftId || got[1].Lifted == nil || got[1].Lifted.ActionId != args.ActionId {
			t.Fatalf("effects %+v", got)
		}
		bodies := mailer.mailed()
		if len(bodies) != 2 {
			t.Fatalf("%d records", len(bodies))
		}
		record, err := ParseAbuseRecord(bodies[1], testAbuseRecordMacKey)
		if err != nil {
			t.Fatal(err)
		}
		if record.ActionId != liftId || record.Kind != model.AbuseActionKindLift || record.Target != args.ActionId.String() {
			t.Fatalf("the lift's record %+v", record)
		}
		_, templates := testAbuseNotices(t, ctx, networkId)
		if len(templates) != 2 || !templates[1].Lift() || templates[1].LiftedKind != string(model.AbuseActionKindHostKill) ||
			templates[1].Target != "shop.root.example" {
			t.Fatalf("notices %+v", templates)
		}
		if events := testAbuseAdminEvents(t, ctx, networkId); len(events) != 2 || events[1] != "abuse.lift abuse_case" {
			t.Fatalf("admin events %v", events)
		}
		if action := model.GetAbuseAction(ctx, args.ActionId); action.ReviewState != model.AbuseReviewStateLiftedWrong {
			t.Fatalf("the lifted action reads %+v", action)
		}
	})
}

// Before ABUSE-M5-06's effects and the sealed mailer exist, an action commits
// and reads as neither applied nor mailed, and the pass leaves it owed.
func TestAbuseActionStaysOwedWithoutEffectsOrMailer(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Testing_PushAbuseConfig("abuse_mailbox: records@mailbox.example\n")()
		_, _, caseId := newTestAbuseCase(t, ctx, false)
		args := testAbuseKillArgs(caseId)
		result, err := ApplyAbuseAction(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		if result.Applied || result.Mailed {
			t.Fatalf("result %+v", result)
		}
		pass := testRunAbuseActionPass(ctx)
		if pass.AppliedCount != 0 || pass.MailedCount != 0 || pass.OwedCount != 1 {
			t.Fatalf("the pass %+v", pass)
		}
		if action := model.GetAbuseAction(ctx, args.ActionId); action.AppliedTime != nil || action.MailedTime != nil {
			t.Fatalf("the row reads %+v", action)
		}
	})
}

// An effect that fails still leaves the record mailed, since a restore needs
// the record most, and the pass applies the effect once it works.
func TestAbuseActionFailedEffectStillMails(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		effects, mailer := newTestAbuseDeps(t)
		effects.err = errors.New("synthetic effect failure")
		_, _, caseId := newTestAbuseCase(t, ctx, false)
		result, err := ApplyAbuseAction(ctx, testAbuseKillArgs(caseId))
		if err != nil {
			t.Fatal(err)
		}
		if result.Applied || !result.Mailed || len(mailer.mailed()) != 1 {
			t.Fatalf("result %+v", result)
		}
		effects.stateLock.Lock()
		effects.err = nil
		effects.stateLock.Unlock()
		if pass := testRunAbuseActionPass(ctx); pass.AppliedCount != 1 || pass.MailedCount != 0 {
			t.Fatalf("the pass %+v", pass)
		}
	})
}

// The notice renders through the shared layout for an action and a lift: one
// subject line, every link on ur.io, no markup in the text part, and the case,
// category and target in both parts.
func TestAbuseActionNoticeTemplateRenders(t *testing.T) {
	caseId := server.NewId()
	until := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	for _, template := range []*AbuseActionNoticeTemplate{
		{
			CaseId:    caseId.String(),
			Category:  string(model.AbuseCategoryPhishing),
			Kind:      string(model.AbuseActionKindHostKill),
			Target:    "shop.root.example",
			UntilTime: &until,
			AppealUrl: "https://ur.io/abuse/appeal?case_id=" + caseId.String(),
		},
		{
			CaseId:   caseId.String(),
			Category: string(model.AbuseCategoryCopyright),
			Kind:     string(model.AbuseActionKindNoticeForward),
			Target:   "files.root.example",
		},
		{
			CaseId:     caseId.String(),
			Category:   string(model.AbuseCategoryPhishing),
			Kind:       string(model.AbuseActionKindLift),
			LiftedKind: string(model.AbuseActionKindHostKill),
			Target:     "shop.root.example",
		},
	} {
		subject, bodyHtml, bodyText, err := RenderEmailTemplate(template)
		if err != nil {
			t.Fatal(err)
		}
		if subject == "" || strings.ContainsAny(subject, "\r\n") || subject != template.Subject() {
			t.Errorf("subject %q", subject)
		}
		for _, part := range []string{bodyHtml, bodyText} {
			if strings.Contains(part, "{{") {
				t.Errorf("an unresolved action in %q", part)
			}
			for _, want := range []string{caseId.String(), template.Target, template.CategoryText(), template.ActionText()} {
				if !strings.Contains(part, want) {
					t.Errorf("%s: a part lacks %q", template.Kind, want)
				}
			}
		}
		if strings.Contains(bodyText, "<") || strings.Contains(bodyText, "&amp;") {
			t.Errorf("the text part holds markup")
		}
		for _, href := range strings.Split(bodyHtml, `href="`)[1:] {
			link := href[:strings.Index(href, `"`)]
			onUr := link == "https://ur.io" || strings.HasPrefix(link, "https://ur.io/")
			if !onUr && !(strings.HasPrefix(link, "mailto:") && strings.HasSuffix(link, "@ur.io")) {
				t.Errorf("a link leaves ur.io: %q", link)
			}
		}
		if template.Lift() && strings.Contains(bodyText, "appeal") {
			t.Errorf("a lift's notice offers an appeal")
		}
		if sms, err := RenderSmsTemplate(template); err != nil || sms != bodyText {
			t.Errorf("the notice has an sms body of its own: %v", err)
		}
	}
}

// A kill restricts its network in the action's own transaction, already at its
// commit, and a lift as wrong clears the restriction in the lift's (§21.7,
// ABUSE-M5-07). The network is read 8 days on, past probation.
func TestAbuseActionMovesTheNetworksStanding(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newTestAbuseDeps(t)
		networkId, _, caseId := newTestAbuseCase(t, ctx, false)
		args := testAbuseKillArgs(caseId)
		offProbation := server.NowUtc().Add(8 * 24 * time.Hour)
		standingAt := func() model.AbuseStanding {
			standing, found := model.GetNetworkAbuseStanding(ctx, networkId, offProbation)
			if !found {
				t.Fatal("no network")
			}
			return standing.Standing
		}
		var committed []model.AbuseStanding
		defer Testing_SetAbuseActionHook(func(step string, actionId server.Id) {
			if step == AbuseActionStepCommitted {
				committed = append(committed, standingAt())
			}
		})()

		if _, err := ApplyAbuseAction(ctx, args); err != nil {
			t.Fatal(err)
		}
		reviewerId := server.NewId()
		if _, err := LiftAbuseAction(ctx, &model.AbuseLiftArgs{
			ActionId:       server.NewId(),
			CaseId:         caseId,
			LiftedActionId: args.ActionId,
			ReviewState:    model.AbuseReviewStateLiftedWrong,
			ReviewerId:     &reviewerId,
		}); err != nil {
			t.Fatal(err)
		}
		if len(committed) != 2 || committed[0] != model.AbuseStandingRestricted || committed[1] != model.AbuseStandingStandard {
			t.Fatalf("the standing at each commit: %v", committed)
		}
	})
}

// The effects end a suspension and then re-derive the restricted row from the
// whole history, so a kill inside the window keeps the network restricted
// when its suspension is lifted as wrong (ABUSE-M5-07).
func TestAbuseEffectsEndSuspensionRederivesTheRow(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newTestAbuseDeps(t)
		networkId, _, caseId := newTestAbuseCase(t, ctx, false)
		if _, err := ApplyAbuseAction(ctx, testAbuseKillArgs(caseId)); err != nil {
			t.Fatal(err)
		}
		now := server.NowUtc()
		if err := model.SetNetworkAbuseSuspended(ctx, networkId, server.NewId(), now); err != nil {
			t.Fatal(err)
		}
		if _, err := DefaultAbuseEffectsDeps().EndNetworkSuspended(ctx, networkId, nil, now); err != nil {
			t.Fatal(err)
		}
		standing, _ := model.GetNetworkAbuseStanding(ctx, networkId, now.Add(8*24*time.Hour))
		if standing.Standing != model.AbuseStandingRestricted || standing.CaseId == nil || *standing.CaseId != caseId {
			t.Fatalf("after the suspension: %+v", standing)
		}
	})
}

// An action lifted while its effect was owed withholds nothing when the pass reaches it: the lift ran first and found
// nothing to return, so the action's own effect would hold the host with no one left to return it. What a run cut short
// had already set is returned.
func TestAbuseActionLiftedWhileOwedWithholdsNothing(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newTestAbuseDeps(t)
		networkId, _, caseId := newTestAbuseCase(t, ctx, false)
		owners := newTestAbuseOwners()
		owners.networkId = networkId
		deps := owners.deps()
		deps.StandingActions = model.GetNetworkStandingAbuseActions
		defer SetAbuseEffects(NewAbuseEffects(deps, nil))()

		// the zone's write fails, so the kill's effect stays owed with its first half set
		args := testAbuseKillArgs(caseId)
		args.Target = "shop"
		owners.failures["dns.host"] = errors.New("the zone's write failed")
		result, err := ApplyAbuseAction(ctx, args)
		if err != nil || result.Applied {
			t.Fatalf("the kill: %+v, %v", result, err)
		}
		lift, err := LiftAbuseAction(ctx, &model.AbuseLiftArgs{
			ActionId: server.NewId(), CaseId: caseId, LiftedActionId: args.ActionId, ReviewState: model.AbuseReviewStateLiftedWrong,
		})
		if err != nil || !lift.Applied {
			t.Fatalf("the lift: %+v, %v", lift, err)
		}

		// the zone's write fails still, so the kill's own effect, tried again, would set the kill and end there, before
		// the look for a lift that follows an effect
		owners.takeOps()
		owners.failures["dns.host"] = errors.New("the zone's write failed")
		if pass := testRunAbuseActionPass(ctx); pass.AppliedCount != 1 || pass.OwedCount != 0 {
			t.Fatalf("the pass %+v, held %s", pass, owners.held())
		}
		if _, killed := owners.tlsKills["shop"]; killed || owners.dnsHosts["shop"] {
			t.Fatalf("a lifted action's effect withheld again: %s", owners.held())
		}
		// not for a moment either: the pass only returns
		for _, op := range owners.takeOps() {
			if strings.HasPrefix(op, "tls.set") || strings.HasPrefix(op, "dns.host") {
				t.Fatalf("the pass withheld a lifted action's host: %s", op)
			}
		}
		if action := model.GetAbuseAction(ctx, args.ActionId); action.AppliedTime == nil || action.ReviewState != model.AbuseReviewStateLiftedWrong {
			t.Fatalf("the lifted action stays owed: %+v", action)
		}
	})
}

// A lift that commits and runs while its action's effect is still running leaves nothing withheld either: the effect
// set its last unit after the lift had returned them all.
func TestAbuseActionLiftedWhileItsEffectRunsWithholdsNothing(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newTestAbuseDeps(t)
		networkId, _, caseId := newTestAbuseCase(t, ctx, false)
		owners := newTestAbuseOwners()
		owners.networkId = networkId
		deps := owners.deps()
		deps.StandingActions = model.GetNetworkStandingAbuseActions
		defer SetAbuseEffects(NewAbuseEffects(deps, nil))()

		args := testAbuseKillArgs(caseId)
		args.Target = "shop"
		lifted := false
		owners.step = func(step string, detail string) {
			if step != AbuseEffectStepDns || lifted {
				return
			}
			// between the kill and the zone's write
			lifted = true
			lift, err := LiftAbuseAction(ctx, &model.AbuseLiftArgs{
				ActionId: server.NewId(), CaseId: caseId, LiftedActionId: args.ActionId, ReviewState: model.AbuseReviewStateLiftedWrong,
			})
			if err != nil || !lift.Applied {
				t.Errorf("the lift: %+v, %v", lift, err)
			}
		}
		result, err := ApplyAbuseAction(ctx, args)
		if err != nil || !result.Applied || !lifted {
			t.Fatalf("the kill: %+v, lifted %t, %v", result, lifted, err)
		}
		if _, killed := owners.tlsKills["shop"]; killed || owners.dnsHosts["shop"] {
			t.Fatalf("the lifted action still withholds: %s", owners.held())
		}
	})
}

// An action a person gave an end returns everything it withheld once the end has passed, as a machine's lift with its
// own notice and record, and stays a strike under the person who took it, who may not decide its appeal. Before the end,
// and for an action with none, nothing is lifted.
func TestAbuseActionEndsAtItsOwnUntil(t *testing.T) {
	requireAbuseTables(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, mailer := newTestAbuseDeps(t)
		networkId, _, caseId := newTestAbuseCase(t, ctx, false)
		owners := newTestAbuseOwners()
		owners.networkId = networkId
		deps := owners.deps()
		deps.StandingActions = model.GetNetworkStandingAbuseActions
		deps.Now = server.NowUtc
		defer SetAbuseEffects(NewAbuseEffects(deps, nil))()

		reviewerId := server.NewId()
		untilTime := server.NowUtc().Add(6 * time.Hour).Truncate(time.Millisecond)
		take := func(kind model.AbuseActionKind, target string, untilTime *time.Time) server.Id {
			t.Helper()
			result, err := ApplyAbuseAction(ctx, &model.AbuseActionArgs{
				ActionId: server.NewId(), CaseId: caseId, Kind: kind, Target: target, UntilTime: untilTime, ReviewerId: &reviewerId, ReviewReason: "confirmed",
			})
			if err != nil || !result.Applied {
				t.Fatalf("%s: %+v, %v", kind, result, err)
			}
			return result.Action.ActionId
		}
		timedId := take(model.AbuseActionKindHostKill, "shop", &untilTime)
		suspendId := take(model.AbuseActionKindNetworkSuspend, networkId.String(), &untilTime)
		openId := take(model.AbuseActionKindHostKill, "blog", nil)
		settings := model.DefaultAbuseSettings()

		if count := LiftEndedAbuseActions(ctx, untilTime.Add(-time.Second), settings); count != 0 || !owners.dnsHosts["shop"] || owners.state != "suspended" {
			t.Fatalf("before the end %d actions were lifted: %s", count, owners.held())
		}
		mailedCount := len(mailer.mailed())
		if count := LiftEndedAbuseActions(ctx, untilTime, settings); count != 2 {
			t.Fatalf("%d actions ended, want the timed kill and the suspension", count)
		}
		if owners.dnsHosts["shop"] || owners.state == "suspended" || owners.zoneSuspended || !owners.dnsHosts["blog"] || len(owners.tlsKills) != 1 {
			t.Fatalf("after the end the owners hold %s", owners.held())
		}
		for _, actionId := range []server.Id{timedId, suspendId} {
			action := model.GetAbuseAction(ctx, actionId)
			if action.ReviewState != model.AbuseReviewStateLifted || action.ReviewerId == nil || *action.ReviewerId != reviewerId {
				t.Fatalf("the ended action reads %+v", action)
			}
		}
		if action := model.GetAbuseAction(ctx, openId); action.ReviewState != model.AbuseReviewStateUpheld {
			t.Fatalf("an action with no end reads %+v", action)
		}
		if ended := len(mailer.mailed()) - mailedCount; ended != 2 {
			t.Fatalf("%d records mailed for two ended actions", ended)
		}
		if count := LiftEndedAbuseActions(ctx, untilTime.Add(time.Hour), settings); count != 0 {
			t.Fatalf("a second pass lifted %d", count)
		}
	})
}
