// SPDX-License-Identifier: MPL-2.0

package controller

// The outbound answer page's server side (QD-1482; mmm/outbound/PLAN.md §3's
// one-tap answer, §9's call invite). team_1_launch's answers are links to
// ur.io's answer page, https://ur.io/f/<token>?job=<answer>. Corporate mail
// scanners follow every link in a message, so opening one saves nothing:
//
//	read    GET /onboarding/feedback/{token}?job=  the answer the link stands
//	        for, the follow-up it picks and whether an answer is saved
//	answer  POST /onboarding/answer  the page's first button saves the answer
//	        on the network's open Team episode. A later press with another
//	        answer changes it
//	call    POST /onboarding/answer/call  the page's second button asks for a
//	        call about Team, once a campaign (Q-OB-21; QD-1495). The yes is
//	        recorded and one email to the support inbox is scheduled in one
//	        transaction. A task sends the email (OutboundCallEmail), so a
//	        failed send is tried again and a second press sends nothing more.
//	        Only a worker that stops between Brevo's answer and the task's
//	        record can send it twice
//
// No sign-in: team_1_launch's signed token is the credential, and no other
// email's token is taken. Each route is on the token endpoints' address
// budget (model.OnboardingTokenRateLimit). An answer says nothing about the
// network but what the link stands for.
//
// Saving an answer sends nothing, so it needs no switch. The call invite's
// email is the stream's only side effect here, and it leaves only while
// reengagement.yml `enabled` is on: with the program off the route records no
// yes, and a yes recorded before waits.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// Why the answer page's routes refused.
const (
	// the token or the answer is none of the launch email's
	onboardingAnswerErrorInvalid = "invalid"
	// the link is past its life
	onboardingAnswerErrorExpired = "expired"
	// the campaign has ended for the reader
	onboardingAnswerErrorEnded = "ended"
	// the call invite is not taken now
	onboardingAnswerErrorUnavailable = "unavailable"
)

// Reads the token of an answer link. Only team_1_launch's emails hold answer
// links, so any other step's token is invalid. refusal is "" when the token is
// good.
func parseOutboundAnswerToken(token string, now time.Time) (claims *onboarding.TokenClaims, refusal string) {
	claims, err := onboarding.Parse(token, now)
	if claims == nil || (err != nil && !errors.Is(err, onboarding.ErrTokenExpired)) || claims.FlowStep != reengagement.StepTeamLaunch {
		return nil, onboardingAnswerErrorInvalid
	}
	if err != nil {
		return nil, onboardingAnswerErrorExpired
	}
	return claims, ""
}

// ----- reading an answer link -----

// What an outbound token's link stands for, for the answer page: the answer
// `job` names, the follow-up it picks and whether an answer is saved. Saves
// nothing, however often it is opened. A link with no answer still opens the
// page; one that names an answer outside the signed version, or an answer on another
// email's token, is refused.
func outboundAnswerLink(ctx context.Context, claims *onboarding.TokenClaims, job string) *OnboardingFeedbackTokenResult {
	launch := claims.FlowStep == reengagement.StepTeamLaunch
	if job != "" && !(launch && reengagement.IsLaunchAnswer(claims.AnswerVersion, job)) {
		return &OnboardingFeedbackTokenResult{Ok: false, Error: onboardingAnswerErrorInvalid}
	}
	result := &OnboardingFeedbackTokenResult{Ok: true, Step: onboarding.SlugFeedback}
	if !launch {
		return result
	}
	result.AnswerVersion = claims.AnswerVersion
	result.Locale = claims.AnswerLocale
	if job != "" {
		result.Answer = job
		result.FollowUp = reengagement.OutboundFollowUp(job)
	}
	saved, _, _ := model.GetNetworkOutboundAnswer(ctx, claims.NetworkId)
	result.AnswerSaved = saved != ""
	return result
}

// ----- saving an answer -----

type OnboardingAnswerArgs struct {
	// the launch email's token, from the answer link
	Token string `json:"token"`
	// the answer the pressed button stands for: the link's `job`
	Answer string `json:"answer"`
}

type OnboardingAnswerResult struct {
	// the answer is the saved one now
	Ok       bool   `json:"ok"`
	Answer   string `json:"answer,omitempty"`
	FollowUp string `json:"follow_up,omitempty"`
	// The page may offer a separate call request for this answer now.
	CallAvailable bool `json:"call_available,omitempty"`
	// invalid | expired | ended
	Error string `json:"error,omitempty"`
}

// Saves the answer a reader pressed the answer page's button for. A press with
// another answer changes it, and a press once the campaign has ended for the
// reader saves nothing.
func OnboardingAnswer(
	args *OnboardingAnswerArgs,
	clientSession *session.ClientSession,
) (*OnboardingAnswerResult, error) {
	if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingTokenRateLimit); err != nil {
		return nil, err
	}
	now := server.NowUtc()
	claims, refusal := parseOutboundAnswerToken(args.Token, now)
	if refusal != "" {
		return &OnboardingAnswerResult{Ok: false, Error: refusal}, nil
	}
	if !reengagement.IsLaunchAnswer(claims.AnswerVersion, args.Answer) {
		return &OnboardingAnswerResult{Ok: false, Error: onboardingAnswerErrorInvalid}, nil
	}
	if !model.SetLaunchAnswer(clientSession.Ctx, claims, args.Answer, now) {
		return &OnboardingAnswerResult{Ok: false, Error: onboardingAnswerErrorEnded}, nil
	}
	_, available := outboundCallRoute(args.Answer)
	return &OnboardingAnswerResult{
		CallAvailable: available,
		Ok:            true,
		Answer:        args.Answer,
		FollowUp:      reengagement.OutboundFollowUp(args.Answer),
	}, nil
}

// ----- the call invite -----

type OnboardingAnswerCallArgs struct {
	// the launch email's token, from the answer link
	Token string `json:"token"`
	// Required on a versioned link. Confirmed against the saved answer under lock.
	Answer string `json:"answer,omitempty"`
}

type OnboardingAnswerCallResult struct {
	// support has the reader's yes
	Ok bool `json:"ok"`
	// invalid | expired | ended | unavailable
	Error string `json:"error,omitempty"`
}

// Takes a reader's yes to the answer page's call invite. The yes is recorded
// once a campaign with one email to the support inbox; a second press answers
// the same and does nothing more.
func OnboardingAnswerCall(
	args *OnboardingAnswerCallArgs,
	clientSession *session.ClientSession,
) (*OnboardingAnswerCallResult, error) {
	if err := model.CheckOnboardingRateLimit(clientSession, model.OnboardingTokenRateLimit); err != nil {
		return nil, err
	}
	now := server.NowUtc()
	claims, refusal := parseOutboundAnswerToken(args.Token, now)
	if refusal != "" {
		return &OnboardingAnswerCallResult{Ok: false, Error: refusal}, nil
	}
	ctx := clientSession.Ctx
	if (claims.AnswerVersion != "" || args.Answer != "") && !reengagement.IsLaunchAnswer(claims.AnswerVersion, args.Answer) {
		return &OnboardingAnswerCallResult{Error: onboardingAnswerErrorInvalid}, nil
	}
	if _, ok := outboundCallRoute(args.Answer); !ok {
		// no email could reach support now, so no yes is promised
		return &OnboardingAnswerCallResult{Ok: false, Error: onboardingAnswerErrorUnavailable}, nil
	}
	// the task is the server's own: it keeps nothing of the reader's request
	owner := session.NewLocalClientSession(ctx, "", nil)
	defer owner.Cancel()
	server.Tx(ctx, func(tx server.PgTx) {
		var yes *model.OutboundCallYes
		yes, refusal = model.AddNetworkOutboundCallInTx(tx, ctx, claims, args.Answer, now)
		if yes != nil && yes.New {
			scheduleOutboundCallEmailInTx(tx, owner, &OutboundCallEmailArgs{
				NetworkId:     claims.NetworkId,
				Episode:       yes.Episode,
				Answer:        yes.Answer,
				AnswerVersion: claims.AnswerVersion,
				AskedAt:       now,
			}, now)
		}
	}, server.TxReadCommitted)
	switch refusal {
	case "":
		return &OnboardingAnswerCallResult{Ok: true}, nil
	case model.OutboundCallChanged:
		return &OnboardingAnswerCallResult{Error: onboardingAnswerErrorInvalid}, nil
	case model.OutboundCallNoAddress:
		return &OnboardingAnswerCallResult{Ok: false, Error: onboardingAnswerErrorUnavailable}, nil
	}
	return &OnboardingAnswerCallResult{Ok: false, Error: onboardingAnswerErrorEnded}, nil
}

// ----- the email to the support inbox -----

type OutboundCallEmailArgs struct {
	NetworkId server.Id `json:"network_id"`
	Episode   int       `json:"episode"`
	// the answer saved when the reader asked, "" when none was
	Answer        string `json:"answer,omitempty"`
	AnswerVersion string `json:"answer_version,omitempty"`
	// when the reader asked
	AskedAt time.Time `json:"asked_at"`
}

// How a call yes's email went.
const (
	outboundCallSent = "sent"
	// no email may leave now, so it waits until RetryAt
	outboundCallHeld = "held"
	// the reader has no address any more, or the yes is too old
	outboundCallDropped = "dropped"
)

type OutboundCallEmailResult struct {
	Outcome string     `json:"outcome"`
	RetryAt *time.Time `json:"retry_at,omitempty"`
}

func scheduleOutboundCallEmailInTx(tx server.PgTx, clientSession *session.ClientSession, args *OutboundCallEmailArgs, at time.Time) {
	task.ScheduleTaskInTx(
		tx,
		OutboundCallEmail,
		args,
		clientSession,
		task.RunOnce("reengagement_outbound_call", args.NetworkId, args.Episode),
		task.RunAt(at),
	)
}

// Sends the support inbox the one email of a call yes. A failed send returns
// an error, so the scheduler tries again.
func OutboundCallEmail(args *OutboundCallEmailArgs, clientSession *session.ClientSession) (*OutboundCallEmailResult, error) {
	return outboundCallEmailAt(args, clientSession, server.NowUtc())
}

// The send at now (the tests' clock).
func outboundCallEmailAt(args *OutboundCallEmailArgs, clientSession *session.ClientSession, now time.Time) (*OutboundCallEmailResult, error) {
	ctx := clientSession.Ctx
	settings := model.Reengagement().OutboundSettings().Call
	if 0 < settings.MaxAge && args.AskedAt.Add(settings.MaxAge).Before(now) {
		glog.Warningf("[reengagement]a call yes of network %s is too old and is not sent\n", args.NetworkId)
		return &OutboundCallEmailResult{Outcome: outboundCallDropped}, nil
	}
	if (args.Answer != "" || args.AnswerVersion != "") && !reengagement.IsLaunchAnswer(args.AnswerVersion, args.Answer) {
		return &OutboundCallEmailResult{Outcome: outboundCallDropped}, nil
	}
	route, ok := outboundCallRoute(args.Answer)
	if !ok {
		retryAt := now.Add(max(0, settings.HoldWait))
		return &OutboundCallEmailResult{Outcome: outboundCallHeld, RetryAt: &retryAt}, nil
	}
	// the address as of now: the task's row keeps none
	readerEmail := model.GetOutboundReaderEmail(ctx, args.NetworkId)
	if readerEmail == "" {
		glog.Infof("[reengagement]a call yes of network %s is not sent: the reader has no email address any more\n", args.NetworkId)
		return &OutboundCallEmailResult{Outcome: outboundCallDropped}, nil
	}
	if err := brevoSendOutboundCall(ctx, route, readerEmail, reengagement.NewOutboundCallMessage(args.AnswerVersion, args.Answer)); err != nil {
		return nil, err
	}
	return &OutboundCallEmailResult{Outcome: outboundCallSent}, nil
}

// Schedules a held email again in the task's completion transaction.
func OutboundCallEmailPost(args *OutboundCallEmailArgs, result *OutboundCallEmailResult, clientSession *session.ClientSession, tx server.PgTx) error {
	if result != nil && result.RetryAt != nil {
		scheduleOutboundCallEmailInTx(tx, clientSession, args, *result.RetryAt)
	}
	return nil
}

// Where the call email goes from and to.
type outboundCallAddresses struct {
	sender  brevoEmailAddress
	support brevoEmailAddress
}

// The call email's addresses, and whether it may leave now: the program is on
// and both addresses are usable.
func outboundCallRoute(answer string) (*outboundCallAddresses, bool) {
	if !ReengagementEnabled() {
		return nil, false
	}
	cfg := model.Reengagement()
	settings := cfg.OutboundSettings().Call
	sender, err := mail.ParseAddress(settings.SenderEmail)
	if err != nil {
		return nil, false
	}
	dest := cfg.EffectiveOutboundSupportEmail()
	if answer == reengagement.AnswerLabs {
		dest = cfg.OutboundHumanMailbox()
	}
	support, err := mail.ParseAddress(dest)
	if err != nil {
		return nil, false
	}
	return &outboundCallAddresses{
		sender:  brevoEmailAddress{Email: sender.Address, Name: settings.SenderName},
		support: brevoEmailAddress{Email: support.Address},
	}, true
}

// One transactional email with its own words, beside the template sends of
// brevoSmtpEmailArgs.
type brevoOutboundCallArgs struct {
	Sender      brevoEmailAddress   `json:"sender"`
	To          []brevoEmailAddress `json:"to"`
	ReplyTo     brevoEmailAddress   `json:"replyTo"`
	Subject     string              `json:"subject"`
	HtmlContent string              `json:"htmlContent"`
	TextContent string              `json:"textContent"`
	Tags        []string            `json:"tags"`
}

// Posts the call email. Any answer that accepts it counts as sent, whatever its
// body holds, so it is not sent twice. An error names only the kind of failure:
// Brevo's own words can repeat the reader's address, and a task's error is
// stored and logged.
func brevoSendOutboundCall(ctx context.Context, route *outboundCallAddresses, readerEmail string, message *reengagement.OutboundCallMessage) error {
	status, _, err := server.HttpPostWithStatus[brevoSmtpEmailResult](
		ctx,
		brevoApiUrl("smtp/email"),
		&brevoOutboundCallArgs{
			Sender:      route.sender,
			To:          []brevoEmailAddress{route.support},
			ReplyTo:     brevoEmailAddress{Email: readerEmail},
			Subject:     message.Subject,
			HtmlContent: message.Html,
			TextContent: message.Text,
			Tags:        []string{reengagement.OutboundCallTag},
		},
		brevoHeader,
		brevoResponseJsonObject[brevoSmtpEmailResult],
	)
	switch {
	case status != nil && 200 <= status.Code && status.Code < 300:
		return nil
	case status != nil:
		return fmt.Errorf("brevo call email: %s", strings.TrimSpace(strconv.Itoa(status.Code)+" "+http.StatusText(status.Code)))
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("brevo call email: %w", context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("brevo call email: %w", context.Canceled)
	}
	return errors.New("brevo call email: no answer")
}
