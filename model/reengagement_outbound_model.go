package model

// The outbound stream's reads and writes (QD-1482; reengagement/outbound.go):
// its candidates, the facts its scan and steps read that the engine's other
// streams do not (whether the reader has a team, the reader's devices, its
// earlier episodes and their arms, the stream's waves), and the one-tap
// answer, kept on the episode's own row (reason, reason_at) and read only by
// this stream's follow-up step (Q-OB-4). No schema change: the episodes,
// sends and answers live in network_reengagement and
// network_reengagement_email as the engine's other streams' do, and the
// episodes' campaign and wave ride on reengage.episode.started's props.
// Every query is bounded by an index and a limit; the candidate scan pages
// the network table in network id order.

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/reengagement"
)

// A mailable network a scan may open an outbound
// episode for, with the facts its order and its cheap filters read.
type OutboundCandidate struct {
	NetworkId server.Id
	// the admin's login, an email address
	UserAuth  string
	CreatedAt time.Time
	// the network's latest connect.day, nil without one on record (it never
	// connected, or connected before the connect.day history)
	LastConnectAt *time.Time
	// the sign-up cohort labeled it likely a bot (signup.likely_bot)
	LikelyBot bool
	// its onboarding enrollment, nil for a network that never entered
	OnboardingCreatedAt *time.Time
	// its onboarding sequence still runs
	OnboardingActive bool
	// an app or the browser extension registered a device for it
	HasDevice bool
}

// One page of the networks the outbound stream may
// mail, in network id order after `after` (the zero id for the first page):
// an email login, product updates on, no marketing suppression and no open
// re-engagement episode (the engine's mailable filter). The caller pages
// until a page comes back short.
func ListOutboundCandidates(ctx context.Context, after server.Id, limit int) (candidates []*OutboundCandidate) {
	if limit <= 0 {
		return
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					candidate.network_id,
					network_user.user_auth,
					candidate.create_time,
					(
						SELECT last_connect.at FROM network_onboarding_event last_connect
						WHERE last_connect.network_id = candidate.network_id AND last_connect.name = $3
						ORDER BY last_connect.at DESC
						LIMIT 1
					),
					EXISTS (
						SELECT 1 FROM network_onboarding_event bot
						WHERE bot.network_id = candidate.network_id AND bot.name = $4
					),
					network_onboarding.created_at,
					COALESCE(network_onboarding.exited_at IS NULL AND network_onboarding.next_step <> '', false),
					EXISTS (SELECT 1 FROM device WHERE device.network_id = candidate.network_id)
				FROM network candidate
				INNER JOIN network_user ON network_user.user_id = candidate.admin_user_id
				LEFT JOIN network_onboarding ON network_onboarding.network_id = candidate.network_id
				WHERE
					candidate.network_id > $1 AND
					network_user.user_auth LIKE '%@%' AND
					`+reengagementMailableFilter+`
				ORDER BY candidate.network_id
				LIMIT $2
			`,
			after,
			limit,
			EventConnectDay,
			EventSignupLikelyBot,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				c := &OutboundCandidate{}
				server.Raise(result.Scan(
					&c.NetworkId,
					&c.UserAuth,
					&c.CreatedAt,
					&c.LastConnectAt,
					&c.LikelyBot,
					&c.OnboardingCreatedAt,
					&c.OnboardingActive,
					&c.HasDevice,
				))
				candidates = append(candidates, c)
			}
		})
	})
	return
}

// Up to `limit` distinct device specs of the
// network's devices (the device table's network index).
func ListNetworkDeviceSpecs(ctx context.Context, networkId server.Id, limit int) (specs []string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT DISTINCT device_spec FROM device WHERE network_id = $1 LIMIT $2`,
			networkId,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var spec string
				server.Raise(result.Scan(&spec))
				specs = append(specs, spec)
			}
		})
	})
	return
}

// NetworkHasTeam is whether the reader behind a network has a team now
// (§7.5's Team model): the network is itself a team (network_team), or its
// admin, the person the stream mails, holds a membership in a team
// (network_member, which only team networks hold), a pending one included.
// ok is false while the binary does not link MG6, which holds those tables:
// a store that cannot answer, so the step skips and retries and never mails.
func NetworkHasTeam(ctx context.Context, networkId server.Id) (hasTeam bool, ok bool) {
	if !server.SidecarMg6Linked() {
		return false, false
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					EXISTS (SELECT 1 FROM network_team WHERE network_team.network_id = $1) OR
					EXISTS (
						SELECT 1
						FROM network
						INNER JOIN network_member ON network_member.user_id = network.admin_user_id
						WHERE network.network_id = $1
					)
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&hasTeam))
				ok = true
			}
		})
	})
	return
}

// One reengage.episode.started of a network: the
// stream, the outbound campaign and its wave's band, and the experiment and
// arm the episode opened in.
type ReengagementEpisodeStart struct {
	At         time.Time
	Stream     string
	Campaign   string
	Band       int
	Experiment string
	Arm        string
}

// The network's episode starts,
// newest first, at most `limit` (the event table's network index).
func ListNetworkReengagementEpisodeStarts(ctx context.Context, networkId server.Id, limit int) (starts []*ReengagementEpisodeStart) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					at,
					COALESCE(props->>'stream', ''),
					COALESCE(props->>'campaign', ''),
					COALESCE((props->>'band')::int, 0),
					COALESCE(props->>'experiment', ''),
					COALESCE(props->>'arm', '')
				FROM network_onboarding_event
				WHERE network_id = $1 AND name = $2
				ORDER BY at DESC
				LIMIT $3
			`,
			networkId,
			EventReengageEpisodeStarted,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				s := &ReengagementEpisodeStart{}
				server.Raise(result.Scan(&s.At, &s.Stream, &s.Campaign, &s.Band, &s.Experiment, &s.Arm))
				starts = append(starts, s)
			}
		})
	})
	return
}

// One day's openings of a campaign, by lapse band: its
// episodes, and how many of them are mailed (not in the holdout).
type OutboundWave struct {
	Day      time.Time
	Band     int
	Episodes int
	Mailed   int
}

// A campaign's waves opened at or after `since`, oldest
// first (reengage.episode.started through the event table's (name, at)
// index).
func ListOutboundWaves(ctx context.Context, campaign string, since time.Time) (waves []*OutboundWave) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					date_trunc('day', at),
					COALESCE((props->>'band')::int, 0),
					COUNT(*),
					COUNT(*) FILTER (WHERE COALESCE(props->>'arm', '') <> $5)
				FROM network_onboarding_event
				WHERE
					name = $1 AND
					$2 <= at AND
					props->>'stream' = $3 AND
					props->>'campaign' = $4
				GROUP BY 1, 2
				ORDER BY 1, 2
			`,
			EventReengageEpisodeStarted,
			since,
			reengagement.StreamOutbound,
			campaign,
			ExperimentVariantHoldout,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				w := &OutboundWave{}
				server.Raise(result.Scan(&w.Day, &w.Band, &w.Episodes, &w.Mailed))
				waves = append(waves, w)
			}
		})
	})
	return
}

// An open outbound episode whose next step is due in a window.
type OutboundDue struct {
	NetworkId server.Id
	UserAuth  string
	Variant   string
}

// The open outbound episodes of the mailed arms whose next
// step falls in [from, to), with their admins' logins, at most `limit`: the
// day's messages the Gmail limit counts before a scan opens more.
func ListOutboundDue(ctx context.Context, from time.Time, to time.Time, limit int) (due []*OutboundDue) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_reengagement.network_id, COALESCE(network_user.user_auth, ''), network_reengagement.variant
				FROM network_reengagement
				INNER JOIN network ON network.network_id = network_reengagement.network_id
				LEFT JOIN network_user ON network_user.user_id = network.admin_user_id
				WHERE
					network_reengagement.stream = $1 AND
					network_reengagement.exited_at IS NULL AND
					network_reengagement.variant <> $2 AND
					$3 <= network_reengagement.next_send_at AND network_reengagement.next_send_at < $4
				LIMIT $5
			`,
			reengagement.StreamOutbound,
			ExperimentVariantHoldout,
			from,
			to,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				d := &OutboundDue{}
				server.Raise(result.Scan(&d.NetworkId, &d.UserAuth, &d.Variant))
				due = append(due, d)
			}
		})
	})
	return
}

// LastReengagementProgramSendAt is the network's latest email of the
// re-engagement engine, its outbound stream's included: what the onboarding
// sequence's one-a-week rule reads, beside its own spacing (QD-1482: the
// 7-day cap counted across every program).
func LastReengagementProgramSendAt(ctx context.Context, networkId server.Id) (at *time.Time) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT MAX(sent_at) FROM network_reengagement_email WHERE network_id = $1`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&at))
			}
		})
	})
	return
}

// ----- the one-tap answer (Q-OB-4, Q-OB-14) -----

// The steps after which a Team episode takes an answer: team_1_launch has
// gone, so its links exist, and the episode has not ended.
func outboundAnswerSteps() []string {
	return []string{reengagement.StepTeamFollow, reengagement.StepTeamReply}
}

// Saves a one-tap answer on the network's open Team
// episode (reason, reason_at), replacing an earlier one (a later tap changes
// it), and answers whether it saved. Only one of the six answers saves, and
// only on an open outbound episode past team_1_launch: an ended episode, an
// episode of another stream or the relaunch saves nothing.
// outbound-answer-links calls it on a button press, never on a link opened.
func SetNetworkOutboundAnswer(ctx context.Context, networkId server.Id, answer string, now time.Time) (saved bool) {
	if !reengagement.IsOutboundAnswer(answer) {
		return false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_reengagement
				SET reason = $2, reason_at = $3
				WHERE
					network_id = $1 AND
					stream = $4 AND
					exited_at IS NULL AND
					next_step = ANY($5::text[])
			`,
			networkId,
			answer,
			now,
			reengagement.StreamOutbound,
			outboundAnswerSteps(),
		))
		saved = 0 < tag.RowsAffected()
	})
	return
}

// The answer saved on the network's latest outbound
// episode and when, and whether that episode is still open; "" when none is
// saved or the latest episode is not the stream's.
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

// ----- the holdouts of every program (QD-1482 (2)) -----

// ReengagementHoldoutOf is the holdout a network is in now, or nil: an
// experiment of any program running at now whose recorded assignment for the
// network is a holdout arm. The program-wide holdout (onboarding.yml's
// `program` surface) holds out every network it assigns there; an onboarding
// experiment holds out the networks enrolled in its window that it assigns
// to the holdout; a re-engagement experiment holds out the networks whose
// episode opened in its holdout arm (episodes as their starts record them,
// and the row's own).
func ReengagementHoldoutOf(
	onboardingConfig *OnboardingConfig,
	reengagementConfig *ReengagementConfig,
	networkId server.Id,
	enrolledAt *time.Time,
	row *NetworkReengagement,
	starts []*ReengagementEpisodeStart,
	now time.Time,
) *ExperimentAssignment {
	if a := onboardingConfig.ProgramHoldout(networkId, now); a != nil {
		return a
	}
	if enrolledAt != nil {
		for _, e := range onboardingConfig.ActiveExperiments(now) {
			if e.Surface == ExperimentSurfaceProgram || !experimentWindowHolds(e, *enrolledAt) {
				continue
			}
			variant := e.Assign(networkId)
			if paused := PausedVariantsForExperiment(e.Id, now); len(paused) != 0 {
				variant = onboarding.EffectiveVariant(variant, e.VariantNames(), paused)
			}
			if variant == ExperimentVariantHoldout {
				return &ExperimentAssignment{ExperimentId: e.Id, Variant: variant}
			}
		}
	}
	running := map[string]bool{}
	for _, e := range reengagementConfig.Experiments {
		if e.Active(now) {
			running[e.Id] = true
		}
	}
	held := func(experiment string, arm string) *ExperimentAssignment {
		if arm == ExperimentVariantHoldout && running[experiment] {
			return &ExperimentAssignment{ExperimentId: experiment, Variant: arm}
		}
		return nil
	}
	if row != nil {
		if a := held(row.ExperimentId, row.Variant); a != nil {
			return a
		}
	}
	for _, s := range starts {
		if a := held(s.Experiment, s.Arm); a != nil {
			return a
		}
	}
	return nil
}

// Whether `at` falls in the experiment's [start,
// stop) window; an open end holds.
func experimentWindowHolds(e *OnboardingExperiment, at time.Time) bool {
	start, err := parseExperimentDay(e.Start)
	if err != nil {
		return false
	}
	stop, err := parseExperimentDay(e.Stop)
	if err != nil {
		return false
	}
	if start != nil && at.Before(*start) {
		return false
	}
	if stop != nil && !at.Before(*stop) {
		return false
	}
	return true
}

// Whether a network's episode starts hold one of the
// campaign's: each campaign goes to a reader once.
func OutboundCampaignHad(starts []*ReengagementEpisodeStart, campaign string) bool {
	for _, s := range starts {
		if s.Stream == reengagement.StreamOutbound && s.Campaign == campaign {
			return true
		}
	}
	return false
}

// Reads rows for tests and tooling.
func scanOutboundRows(result pgx.Rows) []*NetworkReengagement {
	rows := []*NetworkReengagement{}
	for result.Next() {
		rows = append(rows, scanNetworkReengagement(result))
	}
	return rows
}

// Up to `limit` open outbound episodes, by
// network id (bringyourctl's status and the tests).
func ListOpenOutboundEpisodes(ctx context.Context, limit int) (rows []*NetworkReengagement) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT `+networkReengagementColumns+`
				FROM network_reengagement
				WHERE stream = $1 AND exited_at IS NULL
				ORDER BY network_id
				LIMIT $2
			`,
			reengagement.StreamOutbound,
			limit,
		)
		server.WithPgResult(result, err, func() {
			rows = scanOutboundRows(result)
		})
	})
	return
}

// The answer's words as team_1_launch shows them, for
// logs and the answer page's seam.
func OutboundAnswerText(answer string) string {
	switch answer {
	case reengagement.AnswerMachines:
		return "My machines"
	case reengagement.AnswerDomain:
		return "A service on my own domain"
	case reengagement.AnswerAgents:
		return "My AI agents"
	case reengagement.AnswerFiles:
		return "Files we share"
	case reengagement.AnswerSecurity:
		return "Checking it for security"
	case reengagement.AnswerOther:
		return "Something else"
	}
	return strings.TrimSpace(answer)
}
