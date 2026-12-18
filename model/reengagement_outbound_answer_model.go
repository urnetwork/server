package model

// What the outbound answer page saves (QD-1482; mmm/outbound/PLAN.md §3's
// one-tap answer, §9's call invite). Its first button saves the answer the
// reader tapped in team_1_launch, and its second asks for a call about Team.
// Opening the page saves nothing.
//
// Both belong to the network's open Team episode once team_1_launch has gone.
// An episode that ended takes neither, and neither does the relaunch's or
// another stream's. A press locks the network's one re-engagement row, so two
// presses at once take turns, and writes its event in the same transaction.
// The answer is kept on the episode (reason, reason_at), only to choose the
// follow-up (Q-OB-4). The yes to a call is kept as its event, once a campaign.
//
// The page's routes are controller/reengagement_outbound_answer.go.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
)

// The steps a Team episode waits on while it takes a press: team_1_launch has
// gone, so its links exist, and the episode has not ended.
func outboundAnswerSteps() []string {
	return []string{reengagement.StepTeamFollow, reengagement.StepTeamReply}
}

// The open Team episode a press belongs to.
type outboundAnswerEpisode struct {
	networkId    server.Id
	episode      int
	startedAt    time.Time
	platform     string
	experimentId string
	variant      string
	// the saved answer, "" when none is
	answer string
}

// The event of a press, with the episode's experiment and arm as the
// stream's sends carry them.
func (self *outboundAnswerEpisode) event(name string, props map[string]any, at time.Time) *OnboardingEvent {
	validated, err := ValidateServerEvent(name, props)
	server.Raise(err)
	return &OnboardingEvent{
		NetworkId:  self.networkId,
		Name:       name,
		At:         at,
		Platform:   self.platform,
		Experiment: self.experimentId,
		Variant:    self.variant,
		Props:      validated,
	}
}

// Locks the network's open Team episode and reads it. nil when the network has
// none that takes a press. Requires a read committed transaction, so a press
// that waited for another sees what that one wrote.
func lockOutboundAnswerEpisodeInTx(tx server.PgTx, ctx context.Context, networkId server.Id) (episode *outboundAnswerEpisode) {
	result, err := tx.Query(
		ctx,
		`
			SELECT episode, started_at, platform, experiment_id, variant, reason
			FROM network_reengagement
			WHERE
				network_id = $1 AND
				stream = $2 AND
				exited_at IS NULL AND
				next_step = ANY($3::text[])
			FOR UPDATE
		`,
		networkId,
		reengagement.StreamOutbound,
		outboundAnswerSteps(),
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			e := &outboundAnswerEpisode{networkId: networkId}
			server.Raise(result.Scan(&e.episode, &e.startedAt, &e.platform, &e.experimentId, &e.variant, &e.answer))
			episode = e
		}
	})
	if episode != nil && !reengagement.IsOutboundAnswer(episode.answer) {
		episode.answer = ""
	}
	return
}

// A current link belongs only to the episode that sent it. An older link
// carries no episode and cannot modify a choice exclusive to the new version.
func (self *outboundAnswerEpisode) matches(claims *onboarding.TokenClaims) bool {
	if claims.AnswerVersion == "" {
		return claims.TeamEpisode == 0 && (self.answer == "" || reengagement.IsLaunchAnswer("", self.answer))
	}
	return claims.AnswerVersion == onboarding.TeamAnswerVersion && claims.TeamEpisode == self.episode
}

// ----- the one-tap answer (Q-OB-4, Q-OB-14) -----

// Saves a one-tap answer on the network's open Team episode and writes its
// event. A later press with another answer replaces it, and one with the same
// answer changes nothing. Returns whether the answer is the saved one now: an
// choice outside the launch, and a network with no open Team episode past
// team_1_launch, save nothing.
func SetNetworkOutboundAnswer(ctx context.Context, networkId server.Id, answer string, now time.Time) bool {
	return SetLaunchAnswer(ctx, &onboarding.TokenClaims{NetworkId: networkId}, answer, now)
}

// Save only a choice offered by the signed launch on the same episode.
func SetLaunchAnswer(ctx context.Context, claims *onboarding.TokenClaims, answer string, now time.Time) (saved bool) {
	networkId := claims.NetworkId
	if !reengagement.IsLaunchAnswer(claims.AnswerVersion, answer) {
		return false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		saved = false
		episode := lockOutboundAnswerEpisodeInTx(tx, ctx, networkId)
		if episode == nil || !episode.matches(claims) {
			return
		}
		saved = true
		if episode.answer == answer {
			return
		}
		// Request timestamps can arrive out of order. Keep the saved answer
		// and its rollup event in row-lock order at PostgreSQL's precision.
		var savedAt time.Time
		server.Raise(tx.QueryRow(
			ctx,
			`
				UPDATE network_reengagement
				SET reason = $2, reason_at = GREATEST($3::timestamp, reason_at + INTERVAL '1 microsecond')
				WHERE network_id = $1
				RETURNING reason_at
			`,
			networkId,
			answer,
			now,
		).Scan(&savedAt))
		props := map[string]any{
			"answer":    answer,
			"follow_up": reengagement.OutboundFollowUp(answer),
			"flow_step": reengagement.StepTeamLaunch,
		}
		if episode.answer != "" {
			props["changed"] = true
		}
		server.Raise(AddOnboardingEventInTx(tx, ctx, episode.event(EventReengageOutboundAnswerSaved, props, savedAt)))
	}, server.TxReadCommitted)
	return
}

// The answer saved on the network's latest outbound episode and when, and
// whether that episode is still open. "" when none is saved or the latest
// episode is another stream's.
func GetNetworkOutboundAnswer(ctx context.Context, networkId server.Id) (answer string, at *time.Time, open bool) {
	row := GetNetworkReengagement(ctx, networkId)
	if row == nil || row.Stream != reengagement.StreamOutbound {
		return "", nil, false
	}
	open = !row.Exited()
	if !reengagement.IsOutboundAnswer(row.Reason) {
		return "", nil, open
	}
	return row.Reason, row.ReasonAt, open
}

// ----- the call invite (PLAN.md §9; QD-1495) -----

// A reader's yes to the call invite.
type OutboundCallYes struct {
	// the Team episode it belongs to
	Episode int
	// the answer saved on the episode, "" when none is
	Answer string
	// this press recorded it; false when an earlier press had
	New bool
}

// Why a press recorded no yes.
const (
	// the network has no open Team episode past team_1_launch
	OutboundCallEnded = "ended"
	// the network has no email address left to write to
	OutboundCallNoAddress = "no_address"
	// The saved choice no longer matches the invitation on screen.
	OutboundCallChanged = "changed"
)

// Records a yes to the call invite on the network's open Team episode, once:
// a second press of the same campaign finds the first one's event and records
// nothing. Returns the yes, or why there is none. Requires a read committed
// transaction, which the caller's email task joins.
func AddNetworkOutboundCallInTx(tx server.PgTx, ctx context.Context, claims *onboarding.TokenClaims, answer string, now time.Time) (yes *OutboundCallYes, refusal string) {
	networkId := claims.NetworkId
	episode := lockOutboundAnswerEpisodeInTx(tx, ctx, networkId)
	if episode == nil || !episode.matches(claims) {
		return nil, OutboundCallEnded
	}
	if claims.AnswerVersion != "" || answer != "" {
		if !reengagement.IsLaunchAnswer(claims.AnswerVersion, answer) || episode.answer != answer {
			return nil, OutboundCallChanged
		}
	}
	if getOutboundReaderEmail(ctx, tx, networkId) == "" {
		return nil, OutboundCallNoAddress
	}
	yes = &OutboundCallYes{Episode: episode.episode, Answer: episode.answer, New: true}
	result, err := tx.Query(
		ctx,
		`
			SELECT 1
			FROM network_onboarding_event
			WHERE network_id = $1 AND $2 <= at AND name = $3
			LIMIT 1
		`,
		networkId,
		episode.startedAt,
		EventReengageOutboundCallAsked,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			yes.New = false
		}
	})
	if !yes.New {
		return yes, ""
	}
	props := map[string]any{"flow_step": reengagement.StepTeamLaunch}
	if episode.answer != "" {
		props["answer"] = episode.answer
	}
	server.Raise(AddOnboardingEventInTx(tx, ctx, episode.event(EventReengageOutboundCallAsked, props, now)))
	return yes, ""
}

// The email address of the reader behind a network, where support writes
// about the call, or "" when there is none now.
func GetOutboundReaderEmail(ctx context.Context, networkId server.Id) (email string) {
	server.Db(ctx, func(conn server.PgConn) {
		email = getOutboundReaderEmail(ctx, conn, networkId)
	})
	return
}

// The admin's login, which the campaign mailed. If the reader has since turned
// the network into a team in place, its admin is an owner of record with no
// login. The reader is then the team's first Owner, the one member whose id is
// its user's.
func getOutboundReaderEmail(ctx context.Context, query server.PgCanQuery, networkId server.Id) string {
	emailOf := func(userAuth string) string {
		if normalUserAuth, userAuthType := NormalUserAuth(userAuth); userAuthType == UserAuthTypeEmail {
			return normalUserAuth
		}
		return ""
	}
	_, userAuth, ok := getNetworkAdminUserAuth(ctx, query, networkId)
	if !ok {
		return ""
	}
	if email := emailOf(userAuth); email != "" || !server.SidecarMg6Linked() {
		return email
	}
	email := ""
	result, err := query.Query(
		ctx,
		`
			SELECT COALESCE(network_user.user_auth, '')
			FROM network_member
			INNER JOIN network_user ON network_user.user_id = network_member.user_id
			WHERE
				network_member.network_id = $1 AND
				network_member.member_id = network_member.user_id
			LIMIT 1
		`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var userAuth string
			server.Raise(result.Scan(&userAuth))
			email = emailOf(userAuth)
		}
	})
	return email
}
