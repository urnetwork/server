package controller

// §21's one path for every action and lift (ABUSE-M5-05). In order:
//
//  1. One transaction records the row under its caller's action_id, where a
//     second insert of that id adds nothing (which is what makes a retry and a
//     restore idempotent), sets the case's review clock for a machine's action,
//     and owes each Owner and Admin AbuseActionNoticeTemplate through the account
//     message outbox, plus an admin event, unless the case is barred.
//  2. After commit, AbuseEffects runs, and applied_time is set.
//  3. Then §21.10's record is mailed (abuse_record_mail.go), and mailed_time is
//     set.
//
// A crash between the commit and either step leaves the row owed, and
// AbuseActionPass, each minute, finishes it (RetryOwedAbuseActions). So effects
// are idempotent: one may run twice. An effect or mail that fails is left to the
// pass too, and the record goes even when the effect failed, since the record is
// what a restore needs. No step holds a Postgres transaction across the effect
// or the mail (CODESTYLE's Locking).
//
// An effect follows the row as it stands when it runs, not as it was read: an
// action lifted while its effect was owed, or while it ran, withholds nothing,
// whichever of the two finished first (applyAbuseActionEffect). An action a
// person gave an end returns what it withheld once that end has passed, as a
// machine's lift on the same path (LiftEndedAbuseActions), since DNS's host
// suspension, the network's state and a tightened limit have no end of their
// own.
//
// A barred case (a sealing order or CSAM, §21.8) writes no notice, no admin
// event and no hint, and an action on it reveals nothing beyond the deny itself:
// AbuseEffect.Barred carries that to the effects. No statement is signed: a
// server originates only denials (I-4). Logs and metrics carry no network id
// and no target.
//
// api and taskworker install the effects (InstallAbuseEffects, abuse_effects.go)
// and the record mailer (InstallAbuseRecordMailer, abuse_record_mail.go) at
// startup. Until then, and in every other process, each effect and mail
// refuses, each action stays owed with applied_time or mailed_time NULL, and
// the pass keeps retrying: nothing reads as applied or mailed that was not.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The steps around an action's linearization points, which a test hook sees in
// this order.
const (
	AbuseActionStepCommitted    = "abuse.commit.after"
	AbuseActionStepEffectBefore = "abuse.effect.before"
	AbuseActionStepEffectAfter  = "abuse.effect.after"
	AbuseActionStepMailBefore   = "abuse.mail.before"
	AbuseActionStepMailAfter    = "abuse.mail.after"
)

// The least time between two default-level reports of a failed effect, mail,
// hint or intake action: AbuseSettings' ActionReportInterval, read once for the
// process's report limiters here, in abuse_effects.go and in
// abuse_intake_controller.go.
var abuseActionReportInterval = model.DefaultAbuseSettings().ActionReportInterval

// One action's effect, as the effects take it.
type AbuseEffect struct {
	Action *model.AbuseAction
	// the action a lift undoes; nil for any other kind
	Lifted *model.AbuseAction
	// the case is barred: send no hint and reveal nothing beyond the deny
	Barred bool
}

// What an action does outside Postgres: TLS's kill switch, DNS's suspensions,
// §8's hard deny, SMTP's halts and their hints (ABUSE-M5-06, ABUSE-M9-01). Safe
// for concurrent use. ApplyAbuseEffect is idempotent, since a crash between
// commit and effect runs it again, from the request or the action pass, and it
// holds no Postgres transaction across Redis or object I/O. A kind with nothing
// to do outside Postgres, such as a forwarded notice, answers nil.
type AbuseEffects interface {
	ApplyAbuseEffect(ctx context.Context, effect *AbuseEffect) error
}

// No effects are installed, so the action stays owed.
var ErrAbuseEffectsUnavailable = errors.New("abuse effects unavailable")

// What a process has before it installs the real effects
// (InstallAbuseEffects): it refuses every effect, so no action reads as
// applied.
type unavailableAbuseEffects struct{}

// Refuses: see the type.
func (self *unavailableAbuseEffects) ApplyAbuseEffect(ctx context.Context, effect *AbuseEffect) error {
	return ErrAbuseEffectsUnavailable
}

// The process's effects, record mailer and test hook, set at startup.
var abuseActionDeps = struct {
	stateLock sync.Mutex
	effects   AbuseEffects
	mailer    AbuseRecordMailer
	hook      func(step string, actionId server.Id)
}{
	effects: &unavailableAbuseEffects{},
	mailer:  &unavailableAbuseRecordMailer{},
}

// The effects, mailer and hook in force now.
func currentAbuseActionDeps() (AbuseEffects, AbuseRecordMailer, func(step string, actionId server.Id)) {
	abuseActionDeps.stateLock.Lock()
	defer abuseActionDeps.stateLock.Unlock()
	return abuseActionDeps.effects, abuseActionDeps.mailer, abuseActionDeps.hook
}

// Installs the process's effects, returning what puts the previous ones back.
func SetAbuseEffects(effects AbuseEffects) (restore func()) {
	abuseActionDeps.stateLock.Lock()
	defer abuseActionDeps.stateLock.Unlock()
	previous := abuseActionDeps.effects
	abuseActionDeps.effects = effects
	return func() {
		abuseActionDeps.stateLock.Lock()
		defer abuseActionDeps.stateLock.Unlock()
		abuseActionDeps.effects = previous
	}
}

// Installs the process's record mailer, returning what puts the previous one
// back.
func SetAbuseRecordMailer(mailer AbuseRecordMailer) (restore func()) {
	abuseActionDeps.stateLock.Lock()
	defer abuseActionDeps.stateLock.Unlock()
	previous := abuseActionDeps.mailer
	abuseActionDeps.mailer = mailer
	return func() {
		abuseActionDeps.stateLock.Lock()
		defer abuseActionDeps.stateLock.Unlock()
		abuseActionDeps.mailer = previous
	}
}

// Calls hook at each AbuseActionStep until the returned restore: how a test
// holds an action at a step, or ends its goroutine there as a crash would.
func Testing_SetAbuseActionHook(hook func(step string, actionId server.Id)) (restore func()) {
	abuseActionDeps.stateLock.Lock()
	defer abuseActionDeps.stateLock.Unlock()
	previous := abuseActionDeps.hook
	abuseActionDeps.hook = hook
	return func() {
		abuseActionDeps.stateLock.Lock()
		defer abuseActionDeps.stateLock.Unlock()
		abuseActionDeps.hook = previous
	}
}

// Counts effects and mails by step and result (ok, failed, unavailable).
var abuseActionStepCounter = prometheus.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: "urnetwork",
		Subsystem: "abuse",
		Name:      "action_steps_total",
		Help:      "Abuse action effects and record mails after commit, by step and result",
	},
	[]string{"step", "result"},
)

// Registers the step counter with the default registry.
func init() {
	prometheus.MustRegister(abuseActionStepCounter)
}

// The default-level reports of failed effects and mails.
var (
	abuseEffectFailures = newBoundedReport(abuseActionReportInterval)
	abuseMailFailures   = newBoundedReport(abuseActionReportInterval)
)

// What became of an action.
type AbuseActionResult struct {
	Action *model.AbuseAction
	// false when the action id had its row already: a retry or a restore
	Inserted bool
	// whether its effect has run, now or before
	Applied bool
	// whether its record has been mailed, now or before
	Mailed bool
	// for a lift of a revocation: the revocation stands, since nothing returns
	// a revoked certificate, so the network's devices order new ones (§21.6).
	// What the reviewer is told. false where the revocation was still owed at
	// the lift: it never runs then, and the certificates stay good.
	RevocationStands bool
}

// Records and applies one action under its case, the path in the file header.
// The error is the commit's alone: an effect or mail that fails leaves the
// action owed, and the result says so. A binary that does not link MG5 records
// nothing and answers model.ErrAbuseUnlinked.
func ApplyAbuseAction(ctx context.Context, args *model.AbuseActionArgs) (*AbuseActionResult, error) {
	if !server.SidecarMg5Linked() {
		return nil, model.ErrAbuseUnlinked
	}
	settings := model.DefaultAbuseSettings()
	var action *model.AbuseAction
	var abuseCase *model.AbuseCase
	var inserted bool
	var err error
	server.Tx(ctx, func(tx server.PgTx) {
		now := server.NowUtc()
		action, abuseCase, inserted, err = model.RecordAbuseActionInTx(ctx, tx, args, now, settings)
		if err == nil && inserted {
			oweAbuseActionNoticeInTx(ctx, tx, abuseCase, action, nil)
			reevaluateAbuseStandingInTx(ctx, tx, action, now, settings)
		}
	})
	if err != nil {
		return nil, err
	}
	abuseActionStep(AbuseActionStepCommitted, action.ActionId)
	result := &AbuseActionResult{Action: action, Inserted: inserted}
	result.Applied, result.Mailed, _, _ = completeAbuseAction(ctx, abuseCase.Barred, action, nil, true, true)
	return result, nil
}

// Lifts one action through its case, on the same path as ApplyAbuseAction with
// the lift's own id and kind lift (plan-ABUSE-small-readings #11). A lift of an
// action the case does not hold is refused with model.ErrAbuseActionNotFound.
func LiftAbuseAction(ctx context.Context, args *model.AbuseLiftArgs) (*AbuseActionResult, error) {
	if !server.SidecarMg5Linked() {
		return nil, model.ErrAbuseUnlinked
	}
	settings := model.DefaultAbuseSettings()
	var lift *model.AbuseAction
	var lifted *model.AbuseAction
	var abuseCase *model.AbuseCase
	var inserted bool
	var err error
	server.Tx(ctx, func(tx server.PgTx) {
		now := server.NowUtc()
		lift, lifted, abuseCase, inserted, err = model.RecordAbuseLiftInTx(ctx, tx, args, now, settings)
		if err == nil && inserted {
			oweAbuseActionNoticeInTx(ctx, tx, abuseCase, lift, lifted)
			reevaluateAbuseStandingInTx(ctx, tx, lift, now, settings)
		}
	})
	if err != nil {
		return nil, err
	}
	abuseActionStep(AbuseActionStepCommitted, lift.ActionId)
	result := &AbuseActionResult{
		Action:           lift,
		Inserted:         inserted,
		RevocationStands: abuseRevocationStands(lifted),
	}
	result.Applied, result.Mailed, _, _ = completeAbuseAction(ctx, abuseCase.Barred, lift, lifted, true, true)
	return result, nil
}

// Whether a lifted action is a revocation that ran before its lift. The pass
// marks one that was owed then applied too, once it has nothing to return.
func abuseRevocationStands(lifted *model.AbuseAction) bool {
	return lifted.Kind == model.AbuseActionKindCertRevoke && lifted.AppliedTime != nil &&
		(lifted.ReviewTime == nil || !lifted.AppliedTime.After(*lifted.ReviewTime))
}

// Re-derives the network's §21.7 restricted row in the action's or lift's own
// transaction (ABUSE-M5-07): a kill or a network halt restricts its network,
// and a lift as wrong takes it out of the window, so the standing moves in the
// transaction that moved it. A suspension's row is the effects', which
// re-derive once they end it. Nothing for an action with no network.
func reevaluateAbuseStandingInTx(ctx context.Context, tx server.PgTx, action *model.AbuseAction, now time.Time, settings *model.AbuseSettings) {
	if action.NetworkId == nil {
		return
	}
	model.ReevaluateNetworkAbuseStateInTx(ctx, tx, *action.NetworkId, now, settings)
}

// Calls the test hook, if any, with no lock held.
func abuseActionStep(step string, actionId server.Id) {
	_, _, hook := currentAbuseActionDeps()
	if hook != nil {
		hook(step, actionId)
	}
}

// Runs the steps after commit that the row still owes and the caller tries:
// its effect, then its record. Each is marked done only once it succeeded. The
// errors are each step's failure, nil when it succeeded, was done already or
// was not tried.
func completeAbuseAction(
	ctx context.Context,
	barred bool,
	action *model.AbuseAction,
	lifted *model.AbuseAction,
	tryEffect bool,
	tryMail bool,
) (applied bool, mailed bool, effectErr error, mailErr error) {
	effects, mailer, _ := currentAbuseActionDeps()

	applied = action.AppliedTime != nil
	if !applied && tryEffect {
		abuseActionStep(AbuseActionStepEffectBefore, action.ActionId)
		if abuseEffectIsItsRow(action, lifted) {
			effectErr = nil
		} else {
			effectErr = applyAbuseActionEffect(ctx, effects, barred, action, lifted)
		}
		if effectErr == nil {
			model.SetAbuseActionApplied(ctx, action.ActionId, server.NowUtc())
			applied = true
		}
		countAbuseActionStep("effect", effectErr, ErrAbuseEffectsUnavailable, abuseEffectFailures)
		abuseActionStep(AbuseActionStepEffectAfter, action.ActionId)
	}

	mailed = action.MailedTime != nil
	if !mailed && tryMail {
		abuseActionStep(AbuseActionStepMailBefore, action.ActionId)
		mailErr = mailer.MailAbuseRecord(ctx, AbuseRecordOf(action))
		if mailErr == nil {
			model.SetAbuseActionMailed(ctx, action.ActionId, server.NowUtc())
			mailed = true
		}
		countAbuseActionStep("mail", mailErr, ErrAbuseRecordMailerUnavailable, abuseMailFailures)
		abuseActionStep(AbuseActionStepMailAfter, action.ActionId)
	}
	return
}

// Runs one action's or lift's effect, for an action as its row stands now. The
// pass takes an owed action long after it was committed, and a lift may have
// come between: that lift found nothing to return, so an effect run after it
// would withhold what no one returns again. A lifted action's effect is
// therefore its lift's, which also returns what a run cut short had set. A lift
// that commits while the effect runs is read once it has, for the same reason:
// each row commits before its effect, so one of the two sees the other.
func applyAbuseActionEffect(ctx context.Context, effects AbuseEffects, barred bool, action *model.AbuseAction, lifted *model.AbuseAction) error {
	if action.Kind == model.AbuseActionKindLift {
		return effects.ApplyAbuseEffect(ctx, &AbuseEffect{Action: action, Lifted: lifted, Barred: barred})
	}
	if lift := abuseLiftEffectOf(ctx, action.ActionId, barred); lift != nil {
		return effects.ApplyAbuseEffect(ctx, lift)
	}
	if err := effects.ApplyAbuseEffect(ctx, &AbuseEffect{Action: action, Barred: barred}); err != nil {
		return err
	}
	if lift := abuseLiftEffectOf(ctx, action.ActionId, barred); lift != nil {
		return effects.ApplyAbuseEffect(ctx, lift)
	}
	return nil
}

// The effect of the action's lift, or nil while no review has lifted it.
func abuseLiftEffectOf(ctx context.Context, actionId server.Id, barred bool) *AbuseEffect {
	lifted := model.GetAbuseAction(ctx, actionId)
	if lifted == nil || (lifted.ReviewState != model.AbuseReviewStateLifted && lifted.ReviewState != model.AbuseReviewStateLiftedWrong) {
		return nil
	}
	lift := *lifted
	lift.Kind = model.AbuseActionKindLift
	lift.Target = lifted.ActionId.String()
	return &AbuseEffect{Action: &lift, Lifted: lifted, Barred: barred}
}

// Whether the action's row is its whole effect, so that no owner's hook is asked: §21.5's breaker rows and their
// lifts, which smtpedge's send gate reads as they stand on its own refresh (model.GetMailBreakerState). A breaker
// names no network, so there is no unit of one to withhold (ABUSE-M9-02).
func abuseEffectIsItsRow(action *model.AbuseAction, lifted *model.AbuseAction) bool {
	if action.Kind == model.AbuseActionKindMailBreaker {
		return true
	}
	return action.Kind == model.AbuseActionKindLift && lifted != nil && lifted.Kind == model.AbuseActionKindMailBreaker
}

// Counts one step's result and reports a failure at most once per interval,
// naming the step and no id.
func countAbuseActionStep(step string, err error, unavailable error, report *boundedReport) {
	result := "ok"
	switch {
	case err == nil:
	case errors.Is(err, unavailable):
		result = "unavailable"
	default:
		result = "failed"
	}
	abuseActionStepCounter.WithLabelValues(step, result).Inc()
	if err == nil {
		return
	}
	if suppressedCount, ok := report.Allow(time.Now()); ok {
		glog.Infof("[abuse]an action's %s is owed (%s), and the action pass retries it; %d more since the last report\n", step, result, suppressedCount)
	}
	if glog.V(1) {
		glog.Infof("[abuse]an action's %s failed: %s\n", step, err)
	}
}

// The admin event words of an action and a lift: fixed words, never input.
const (
	adminEventActionAbuseAction = "abuse.action"
	adminEventActionAbuseLift   = "abuse.lift"
	adminEventTargetAbuseCase   = "abuse_case"
)

// Owes the notice of an action or lift to each Owner and Admin, and its admin
// event, in the action's own transaction, unless the case is barred or names
// no network. The notice key is the action and the recipient, so a rerun owes
// one notice each. Each message carries the network's id, by which the
// delivery names the network in the notice (QD-1225).
func oweAbuseActionNoticeInTx(
	ctx context.Context,
	tx server.PgTx,
	abuseCase *model.AbuseCase,
	action *model.AbuseAction,
	lifted *model.AbuseAction,
) {
	if abuseCase.Barred || abuseCase.NetworkId == nil {
		return
	}
	networkId := *abuseCase.NetworkId
	template := &AbuseActionNoticeTemplate{
		CaseId:    abuseCase.CaseId.String(),
		Category:  string(action.Category),
		Kind:      string(action.Kind),
		Target:    action.Target,
		UntilTime: action.UntilTime,
		AppealUrl: abuseAppealUrl(server.GetAbuseConfig().AppealUrl(), abuseCase.CaseId),
	}
	eventAction := adminEventActionAbuseAction
	if lifted != nil {
		template.LiftedKind = string(lifted.Kind)
		template.Target = lifted.Target
		template.UntilTime = nil
		eventAction = adminEventActionAbuseLift
	}
	messages := []*accountMessage{}
	// a reviewer's allow of a held name withholds nothing and is appealed by no one, so it mails no notice, which
	// says an action holds and may be appealed; the network's retry passing is its answer, and the admin event
	// below records it (ABUSE-M5-08)
	recipients := model.AbuseNoticeRecipientsInTx(ctx, tx, networkId)
	if action.Kind == model.AbuseActionKindScreenAllow || (lifted != nil && lifted.Kind == model.AbuseActionKindScreenAllow) {
		recipients = nil
	}
	for _, recipient := range recipients {
		messages = append(messages, &accountMessage{
			key:       action.ActionId.String() + "/" + recipient,
			networkId: &networkId,
			userAuth:  recipient,
			template:  template,
		})
	}
	addAccountMessagesInTx(ctx, tx, messages)

	caseId := abuseCase.CaseId
	model.AddAdminEventInTx(ctx, tx, &model.AdminEvent{
		NetworkId:  networkId,
		ActorKind:  model.AdminEventActorSystem,
		Action:     eventAction,
		TargetKind: adminEventTargetAbuseCase,
		TargetId:   &caseId,
		Result:     model.AdminEventResultOk,
	})
}

// The appeal link of a case: abuse.yml's appeal_url with the case id, an opaque
// id (I-13), or "" when the file names none. GET /abuse/cases carries the same
// link (model.AbuseCaseAppealUrl).
func abuseAppealUrl(appealUrl string, caseId server.Id) string {
	return model.AbuseCaseAppealUrl(appealUrl, caseId)
}

// What one pass of AbuseActionPass did.
type AbuseActionPassResult struct {
	AppliedCount int
	MailedCount  int
	// owed actions the pass reached and could not finish
	OwedCount int
	// where the next pass begins: after the last action this one took where its
	// time ended it, else the zero cursor, the oldest owed one
	Next model.AbuseActionCursor
}

// One pass over actions whose effect or record is owed: those older than
// ActionPassGrace, oldest first after the given cursor, in batches of
// ActionPassBatchSize, until none is left, ActionPassMaxTime has passed or ctx
// ends, both asked before each action, so that slow effects leave the pass's
// other half its time. The next pass goes on where time ended this one
// (Next): begun at the oldest again, a few slow actions that stay owed would
// take every pass's time, and a kill behind them would never be tried again.
// An effect or mail that answers unavailable stops that step for the rest of
// the pass, since each further try would fail the same way. A binary that does
// not link MG5 does nothing.
func RetryOwedAbuseActions(ctx context.Context, now time.Time, after model.AbuseActionCursor, settings *model.AbuseSettings) *AbuseActionPassResult {
	result := &AbuseActionPassResult{}
	if !server.SidecarMg5Linked() {
		return result
	}
	startTime := time.Now()
	createdBefore := now.Add(-settings.ActionPassGrace)
	effectsUnavailable := false
	mailerUnavailable := false
	timeEnded := func() bool {
		return ctx.Err() != nil || settings.ActionPassMaxTime <= time.Since(startTime)
	}
	cursor := after
	taken := after
	for {
		if timeEnded() {
			result.Next = taken
			return result
		}
		actions, next := model.ListOwedAbuseActions(ctx, createdBefore, cursor, settings.ActionPassBatchSize)
		if len(actions) == 0 {
			return result
		}
		cursor = next
		for _, action := range actions {
			if effectsUnavailable && mailerUnavailable {
				return result
			}
			if timeEnded() {
				result.Next = taken
				return result
			}
			taken = model.AbuseActionCursor{CreateTime: action.CreateTime, ActionId: action.ActionId}
			abuseCase := model.GetAbuseCase(ctx, action.CaseId)
			var lifted *model.AbuseAction
			if action.Kind == model.AbuseActionKindLift {
				if liftedId, err := server.ParseId(action.Target); err == nil {
					lifted = model.GetAbuseAction(ctx, liftedId)
				}
			}
			if abuseCase == nil || (action.Kind == model.AbuseActionKindLift && lifted == nil) {
				// a row whose case or lifted action is gone cannot be finished
				result.OwedCount += 1
				continue
			}
			wasApplied := action.AppliedTime != nil
			wasMailed := action.MailedTime != nil
			applied, mailed, effectErr, mailErr := completeAbuseAction(
				ctx, abuseCase.Barred, action, lifted, !effectsUnavailable, !mailerUnavailable,
			)
			if applied && !wasApplied {
				result.AppliedCount += 1
			}
			if mailed && !wasMailed {
				result.MailedCount += 1
			}
			if !applied || !mailed {
				result.OwedCount += 1
			}
			if errors.Is(effectErr, ErrAbuseEffectsUnavailable) {
				effectsUnavailable = true
			}
			if errors.Is(mailErr, ErrAbuseRecordMailerUnavailable) {
				mailerUnavailable = true
			}
		}
	}
}

// The review reason of the lift an action's own end takes: fixed words.
const abuseActionEndedLiftReason = "the action's own end passed"

// Lifts each action a person gave an end once now has reached it, in end
// order, until none is left, ActionPassMaxTime has passed or ctx ends, and
// answers how many. The kill switch and a zone's suspension end by themselves,
// but a host's withheld records, a suspended network's state and a tightened
// limit do not, so without this the network stays withheld past the end the
// person chose and its notice named. The lift is a machine's and no review: the
// action stays a strike, and keeps the person who took it as its reviewer. One
// that fails is taken again by the next pass. A binary that does not link MG5
// does nothing.
func LiftEndedAbuseActions(ctx context.Context, now time.Time, settings *model.AbuseSettings) (liftedCount int) {
	if !server.SidecarMg5Linked() {
		return 0
	}
	startTime := time.Now()
	cursor := model.AbuseEndedActionCursor{}
	for {
		actions, next := model.ListEndedAbuseActions(ctx, now, cursor, settings.ActionPassBatchSize)
		if len(actions) == 0 {
			return liftedCount
		}
		cursor = next
		for _, action := range actions {
			if ctx.Err() != nil || settings.ActionPassMaxTime <= time.Since(startTime) {
				return liftedCount
			}
			result, err := LiftAbuseAction(ctx, &model.AbuseLiftArgs{
				ActionId:       server.NewId(),
				CaseId:         action.CaseId,
				LiftedActionId: action.ActionId,
				ReviewState:    model.AbuseReviewStateLifted,
				ReviewReason:   abuseActionEndedLiftReason,
			})
			if err != nil {
				// a person's lift took it first, or its case is gone
				continue
			}
			if result.Inserted {
				liftedCount += 1
			}
		}
	}
}

// The account message an action or lift owes each Owner and Admin (§21.8's
// notice): category, target, case id and appeal link, never the reporter, the
// report or a reviewer. Email only: a phone number gets no SMS, as only account
// security goes by text.
//
// It names the network it is about, "your URnetwork network <name>", in its
// subject, its preheader, its first line and its footer (owner decision 725,
// QD-1225), as the security notices do (QD-1216): it reaches the network's
// admin of record and each standing Owner and Admin of a Team at their own
// addresses, each with a network of its own and perhaps in other Teams, and its
// Target line, a host, a label or a sending domain, does not say which network
// to look at or appeal for. The delivery reads the name of the outbox row's
// network as it stands when the notice is sent (nameAccountMessageNetwork), so
// a renamed network's waiting notice shows its current name and the outbox
// stores no name. A personal network's notice names it too.
type AbuseActionNoticeTemplate struct {
	CaseId   string
	Category string
	Kind     string
	// for a lift, the lifted action's kind; empty otherwise
	LiftedKind string
	// the host, label, sending domain or network acted on; for a lift, the
	// lifted action's
	Target    string
	UntilTime *time.Time
	// the case's appeal link, empty when abuse.yml names none
	AppealUrl string
	BaseTemplate
	securityNoticeNetwork
}

// The template's files under email_templates.
func (self *AbuseActionNoticeTemplate) Name() string {
	return "abuse_action_notice"
}

// Whether the notice is of a lift.
func (self *AbuseActionNoticeTemplate) Lift() bool {
	return self.Kind == string(model.AbuseActionKindLift)
}

// The subject: what happened, and in which network, with no target.
func (self *AbuseActionNoticeTemplate) Subject() string {
	network := self.Network()
	if self.Lift() {
		return "An abuse action on " + network + " was lifted"
	}
	if self.Kind == string(model.AbuseActionKindNoticeForward) {
		return "A copyright notice about " + network
	}
	return "An abuse action on " + network
}

// The category in words.
func (self *AbuseActionNoticeTemplate) CategoryText() string {
	switch model.AbuseCategory(self.Category) {
	case model.AbuseCategorySpam:
		return "Spam"
	case model.AbuseCategoryPhishing:
		return "Phishing"
	case model.AbuseCategoryMalware:
		return "Malware"
	case model.AbuseCategoryCommandAndControl:
		return "Command and control"
	case model.AbuseCategoryCopyright:
		return "Copyright"
	case model.AbuseCategoryExposedPanel:
		return "An exposed agent or admin panel"
	case model.AbuseCategoryCompromise:
		return "A compromised device"
	case model.AbuseCategoryThreatToLife:
		return "A threat to life"
	case model.AbuseCategoryBrand:
		return "A brand name held for review"
	}
	return "Other"
}

// An action kind in words.
func abuseActionKindText(kind string) string {
	switch model.AbuseActionKind(kind) {
	case model.AbuseActionKindNoticeForward:
		return "Copyright notice forwarded"
	case model.AbuseActionKindHostKill:
		return "Host blocked"
	case model.AbuseActionKindLabelKill:
		return "Name blocked"
	case model.AbuseActionKindCertRevoke:
		return "Certificate revoked"
	case model.AbuseActionKindZoneSuspend:
		return "DNS zone suspended"
	case model.AbuseActionKindHostSuspend:
		return "Host suspended in DNS"
	case model.AbuseActionKindNetworkSuspend:
		return "Network suspended"
	case model.AbuseActionKindMailHalt:
		return "Sending halted"
	case model.AbuseActionKindMailLabelHalt:
		return "Sending halted for one address"
	case model.AbuseActionKindLimitTighten:
		return "Limit tightened"
	case model.AbuseActionKindScreenAllow:
		return "Name allowed after review"
	}
	return "Action taken"
}

// The action in words; for a lift, what was lifted.
func (self *AbuseActionNoticeTemplate) ActionText() string {
	if self.Lift() {
		return "Lifted: " + abuseActionKindText(self.LiftedKind)
	}
	return abuseActionKindText(self.Kind)
}

// When the action ends by itself, in UTC, or "" when only a lift ends it.
func (self *AbuseActionNoticeTemplate) UntilText() string {
	if self.UntilTime == nil {
		return ""
	}
	return self.UntilTime.UTC().Format("January 2, 2006, 15:04 UTC")
}

// The headline, in the html part's case: what happened, in a few words. The
// layout sets a headline in capitals, two to four words (EMAIL1.md), so it
// names no network, as no security notice's does: the subject, preheader,
// first line and footer name it, and the headline no longer says "your
// network" (QD-1225).
func (self *AbuseActionNoticeTemplate) Headline() string {
	if self.Lift() {
		return "Abuse action lifted"
	}
	return "Abuse action taken"
}

// The headline in the text part's upper case.
func (self *AbuseActionNoticeTemplate) TextHeadline() string {
	return strings.ToUpper(self.Headline())
}
