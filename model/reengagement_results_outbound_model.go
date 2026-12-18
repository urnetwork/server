package model

// What the results rollup reads of the outbound campaigns' episodes besides
// their own events (QD-1482, QD-1493, QD-1494; reengagement/results_outbound.go
// says what each measure counts):
//
//	team launch   network_admin_event, the team's creation (team.create) and
//	              its invitations (member_invite.create), each with its time.
//	              network_team and network_invite keep neither: a team's row has
//	              no time, and an invitation's goes once accepted or expired. A
//	              team is the reader's own network, converted in place
//	              (network_team_model.go), so both stand in that network's log.
//	              device, the ur CLI's current registrations
//	relaunch      reengagement.yml, Bot's release date for the platform
//
// The team tables arrive with MG1 and MG6. The rollup checks that they are
// present before reading them. First Burner address creation stays in the
// network's encrypted mailcfg (§15.9), outside the rollup's sources.
//
// One statement a source and cohort day, each read by network through an index
// and bounded by the day's outbound episodes.

import (
	"context"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/reengagement"
)

// Fills the outbound episodes' own facts. Episodes of other streams have none
// (Facts.Outbound is nil) and are left as they are.
func loadReengagementOutboundResultsInConn(ctx context.Context, conn server.PgConn, cfg *ReengagementConfig, settings *reengagement.ResultsSettings, episodes []*ReengagementCohortEpisode) {
	byCampaign := map[string][]*ReengagementCohortEpisode{}
	for _, e := range episodes {
		if f := e.Facts.Outbound; f != nil {
			byCampaign[f.Campaign] = append(byCampaign[f.Campaign], e)
		}
	}
	if team := byCampaign[reengagement.OutboundCampaignTeam]; 0 < len(team) {
		var hasTeam, hasDevice bool
		server.Raise(conn.QueryRow(ctx, `
			SELECT to_regclass('network_admin_event') IS NOT NULL
				AND to_regclass('network_team') IS NOT NULL,
				to_regclass('device') IS NOT NULL
		`).Scan(&hasTeam, &hasDevice))
		measured := reengagement.MeasureAnswers | reengagement.MeasureBillAndLabs
		if hasTeam && server.SidecarMg1Linked() && server.SidecarMg6Linked() {
			loadOutboundTeamResultsInConn(ctx, conn, settings, team)
			measured |= reengagement.MeasureTeams | reengagement.MeasureTeammatesInvited
		}
		if hasDevice {
			loadOutboundCliResultsInConn(ctx, conn, cfg.OutboundSettings(), settings, team)
			measured |= reengagement.MeasureCliTwoDevices
		}
		for _, e := range team {
			e.Facts.Outbound.Measured = measured
		}
	}
	if relaunch := byCampaign[reengagement.OutboundCampaignRelaunch]; 0 < len(relaunch) {
		released := cfg.OutboundReleased(reengagement.TemplateRelaunchBot, reengagement.VariantLapsed)
		for _, e := range relaunch {
			e.Facts.Outbound.Measured = reengagement.MeasureBotReleased
			if at, ok := reengagement.OutboundReleaseAt(released, e.Platform); ok {
				e.Facts.Outbound.BotReleasedAt = &at
			}
		}
	}
}

// The episodes' networks and first steps, in order, as a statement unnests
// them.
func outboundResultsKeys(episodes []*ReengagementCohortEpisode) (networkIds []server.Id, stepAts []time.Time) {
	for _, e := range episodes {
		networkIds = append(networkIds, e.NetworkId)
		stepAts = append(stepAts, e.Facts.FirstStepAt)
	}
	return
}

// When each network became a team and when its invitations were made, from the
// first step to the longest window's end.
func loadOutboundTeamResultsInConn(ctx context.Context, conn server.PgConn, settings *reengagement.ResultsSettings, episodes []*ReengagementCohortEpisode) {
	networkIds, stepAts := outboundResultsKeys(episodes)
	result, err := conn.Query(
		ctx,
		`
			SELECT
				episode.ordinal,
				COALESCE(events.team_ats, '{}'),
				COALESCE(events.invite_ats, '{}')
			FROM unnest($1::uuid[], $2::timestamp[]) WITH ORDINALITY AS episode(network_id, step_at, ordinal)
			CROSS JOIN LATERAL (
				SELECT
					array_agg(e.event_time ORDER BY e.event_time) FILTER (WHERE e.action = $3) AS team_ats,
					array_agg(e.event_time ORDER BY e.event_time) FILTER (WHERE e.action = $4) AS invite_ats
				FROM network_admin_event e
				WHERE
					e.network_id = episode.network_id AND
					e.action IN ($3, $4) AND
					e.result = $5 AND
					episode.step_at <= e.event_time AND
					e.event_time <= episode.step_at + make_interval(secs => $6)
			) events
		`,
		networkIds,
		stepAts,
		AdminEventActionTeamCreate,
		AdminEventActionMemberInviteCreate,
		AdminEventResultOk,
		settings.TeamHorizon().Seconds(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var ordinal int
			var teamAts, inviteAts []time.Time
			server.Raise(result.Scan(&ordinal, &teamAts, &inviteAts))
			f := episodes[ordinal-1].Facts.Outbound
			f.TeamCreatedAts, f.TeammateInvitedAts = teamAts, inviteAts
		}
	})
}

// The earliest current registrations with a CLI device spec, through the
// window's end. Include registrations from before the launch to establish
// when the device threshold was reached. Removed devices or updated specs can
// change the observation when the cohort is recomputed.
func loadOutboundCliResultsInConn(ctx context.Context, conn server.PgConn, outbound *reengagement.OutboundSettings, settings *reengagement.ResultsSettings, episodes []*ReengagementCohortEpisode) {
	specs := []string{}
	for _, spec := range outbound.CliDeviceSpecs {
		if spec = strings.ToLower(strings.TrimSpace(spec)); spec != "" {
			specs = append(specs, spec)
		}
	}
	networkIds, stepAts := outboundResultsKeys(episodes)
	result, err := conn.Query(
		ctx,
		`
			SELECT
				episode.ordinal,
				array_agg(cli.create_time ORDER BY cli.create_time)
			FROM unnest($1::uuid[], $2::timestamp[]) WITH ORDINALITY AS episode(network_id, step_at, ordinal)
			INNER JOIN LATERAL (
				SELECT device.create_time
				FROM device
				WHERE
					device.network_id = episode.network_id AND
					lower(btrim(device.device_spec)) = ANY($3::text[]) AND
					device.create_time <= episode.step_at + make_interval(secs => $4)
				ORDER BY device.create_time, device.device_id
				LIMIT $5
			) cli ON true
			GROUP BY episode.ordinal
		`,
		networkIds,
		stepAts,
		specs,
		settings.CliTwoDevices21d.Seconds(),
		max(1, settings.CliDevices),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var ordinal int
			var deviceAts []time.Time
			server.Raise(result.Scan(&ordinal, &deviceAts))
			episodes[ordinal-1].Facts.Outbound.CliDeviceAts = deviceAts
		}
	})
}
