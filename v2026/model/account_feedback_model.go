package model

import (
	"strings"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
	"github.com/urnetwork/server/v2026/session"
)

type FeedbackSendArgs struct {
	Uses  FeedbackSendUses  `json:"uses"`
	Needs FeedbackSendNeeds `json:"needs"`
	// 1 to 5 stars; anything else is stored as no rating (feedbackStarCount)
	StarCount int `json:"star_count"`
	// the answer the campaign email's feedback link carried (its why=), when
	// the link opened the form; stored only as one of the emails' reason ids
	// (feedbackEmailReason)
	EmailReason string `json:"email_reason,omitempty"`
}
type FeedbackSendUses struct {
	Personal bool `json:"personal"`
	Business bool `json:"business"`
}
type FeedbackSendNeeds struct {
	Private          bool    `json:"private"`
	Safe             bool    `json:"safe"`
	Global           bool    `json:"global"`
	Collaborate      bool    `json:"collaborate"`
	AppControl       bool    `json:"app_control"`
	BlockDataBrokers bool    `json:"block_data_brokers"`
	BlockAds         bool    `json:"block_ads"`
	Focus            bool    `json:"focus"`
	ConnectServers   bool    `json:"connect_servers"`
	RunServers       bool    `json:"run_servers"`
	PreventCyber     bool    `json:"prevent_cyber"`
	Audit            bool    `json:"audit"`
	ZeroTrust        bool    `json:"zero_trust"`
	Visualize        bool    `json:"visualize"`
	Other            *string `json:"other"`
}

// The star rating's scale (sdk feedback_view_controller.go feedbackRatingMin,
// feedbackRatingMax).
const (
	feedbackStarCountMin = 1
	feedbackStarCountMax = 5
)

type FeedbackSendResult struct {
	FeedbackId server.Id `json:"feedback_id"`
}

// The email answer a feedback stores (account_feedback.email_reason): one of
// the reason ids of the emails whose feedback links carry one (why=), the
// onboarding feedback email's four (onboarding.Reason*, older links' 1..4
// normalized) and the re-engagement R2 email's five
// (reengagement.R2Reasons). Any other value, free text included, is no
// reason (""), so the column never holds what a client wrote.
func feedbackEmailReason(reason string) string {
	code := onboarding.FeedbackReasonCode(reason)
	switch code {
	case onboarding.ReasonNotNeeded, onboarding.ReasonNotWorking, onboarding.ReasonTrust, onboarding.ReasonOther:
		return code
	}
	if reengagement.IsR2Reason(code) {
		return code
	}
	return ""
}

// The rating a feedback stores (account_feedback.star_count): 1 to 5 stars as
// sent, and anything else as 0, no rating, which is the column's default and
// what the apps send for none. A rating is never a reason to refuse a
// feedback: older Windows and Linux builds send their cleared rating control's
// -1, and the feedback's text counts whatever came with it. A mean of ratings
// reads 1 to 5 only: 0 is no rating, and rows from before this rule hold
// whatever number was sent.
func feedbackStarCount(starCount int) int {
	if starCount < feedbackStarCountMin || feedbackStarCountMax < starCount {
		return 0
	}
	return starCount
}

// The text a feedback stores (account_feedback.needs_other): as sent, without
// the NUL characters JSON can carry and a PostgreSQL text cannot hold, which
// would fail the insert and lose the whole feedback.
func feedbackText(text *string) *string {
	if text == nil {
		return nil
	}
	stored := strings.ReplaceAll(*text, "\x00", "")
	return &stored
}

func FeedbackSend(
	feedbackSend FeedbackSendArgs,
	session *session.ClientSession,
) (*FeedbackSendResult, error) {

	var feedbackId server.Id

	// NULL when no email answer led to the feedback
	var emailReason *string
	if reason := feedbackEmailReason(feedbackSend.EmailReason); reason != "" {
		emailReason = &reason
	}

	server.Tx(session.Ctx, func(tx server.PgTx) {
		feedbackId = server.NewId()
		_, err := tx.Exec(
			session.Ctx,
			`
				INSERT INTO account_feedback
				(
					feedback_id,
					network_id,
					user_id,
					uses_personal,
					uses_business,
					needs_private,
					needs_safe,
					needs_global,
					needs_collaborate,
					needs_app_control,
					needs_block_data_brokers,
					needs_block_ads,
					needs_focus,
					needs_connect_servers,
					needs_run_servers,
					needs_prevent_cyber,
					needs_audit,
					needs_zero_trust,
					needs_visualize,
					needs_other,
					star_count,
					email_reason
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
			`,
			&feedbackId,
			&session.ByJwt.NetworkId,
			&session.ByJwt.UserId,
			feedbackSend.Uses.Personal,
			feedbackSend.Uses.Business,
			feedbackSend.Needs.Private,
			feedbackSend.Needs.Safe,
			feedbackSend.Needs.Global,
			feedbackSend.Needs.Collaborate,
			feedbackSend.Needs.AppControl,
			feedbackSend.Needs.BlockDataBrokers,
			feedbackSend.Needs.BlockAds,
			feedbackSend.Needs.Focus,
			feedbackSend.Needs.ConnectServers,
			feedbackSend.Needs.RunServers,
			feedbackSend.Needs.PreventCyber,
			feedbackSend.Needs.Audit,
			feedbackSend.Needs.ZeroTrust,
			feedbackSend.Needs.Visualize,
			feedbackText(feedbackSend.Needs.Other),
			feedbackStarCount(feedbackSend.StarCount),
			emailReason,
		)
		server.Raise(err)
	})

	result := &FeedbackSendResult{
		FeedbackId: feedbackId,
	}
	return result, nil
}

type GetFeedbackResult struct {
	FeedbackId server.Id
	NetworkId  server.Id
}

func GetFeedbackById(
	feedbackId *server.Id,
	session *session.ClientSession,
) (feedback *GetFeedbackResult, err error) {

	server.Tx(session.Ctx, func(tx server.PgTx) {
		result, err := tx.Query(
			session.Ctx,
			`
					SELECT
						feedback_id,
						network_id
					FROM
						account_feedback
					WHERE feedback_id = $1
				`,
			feedbackId,
		)

		server.WithPgResult(result, err, func() {

			if result.Next() {

				feedback = &GetFeedbackResult{}

				server.Raise(
					result.Scan(
						&feedback.FeedbackId,
						&feedback.NetworkId,
					),
				)
			}
		})
	})
	return
}
