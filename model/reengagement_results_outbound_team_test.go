//go:build sidecar_pending

package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/reengagement"
	"github.com/urnetwork/server/session"
)

// A personal network that the stream mails, with its owner signed in.
type outboundResultsReader struct {
	networkId server.Id
	userId    server.Id
	owner     *session.ClientSession
}

func newOutboundResultsReader(t testing.TB, ctx context.Context, label string) *outboundResultsReader {
	t.Helper()
	networkId, userId, _, personal := testTeamPersonalNetwork(t, ctx, label)
	signed, err := session.MintNetworkSession(ctx, session.NewByJwt(networkId, userId, personal.ByJwt.NetworkName, false, false), "password")
	if err != nil {
		t.Fatalf("the owner's session: %v", err)
	}
	byJwt, err := session.ParseByJwt(ctx, signed)
	if err != nil {
		t.Fatalf("the owner's session does not parse: %v", err)
	}
	return &outboundResultsReader{networkId: networkId, userId: userId, owner: session.Testing_CreateClientSession(ctx, byJwt)}
}

// Converts the reader's network into a team, as POST /network/team-create does.
func (self *outboundResultsReader) makeTeam(t testing.TB) {
	t.Helper()
	made, err := testNetworkTeams(server.NowUtc).convert(&CreateNetworkTeamArgs{}, self.owner)
	if err != nil || made.Error != nil {
		t.Fatalf("team-create: %v %+v", err, made)
	}
	self.owner.ByJwt.MemberId = made.MemberId
}

// Invites email into the reader's team, as POST /network/member-invite does.
func (self *outboundResultsReader) invite(t testing.TB, email string) {
	t.Helper()
	invites := &networkInvites{
		settings: DefaultNetworkInviteSettings(),
		now:      server.NowUtc,
		tierOf:   func(ctx context.Context, networkId server.Id) NetworkTier { return NetworkTierTeam },
	}
	invited, err := invites.create(&CreateNetworkMemberInviteArgs{Email: email, Role: NetworkMemberRoleMember, ExpireDays: 7}, self.owner)
	if err != nil || invited.Error != nil {
		t.Fatalf("invite: %v %+v", err, invited)
	}
}

// The Team launch's measures, per arm, from the team tables: a reader's own
// network turned into a team after the launch, its invitations (the spent ones
// too, whose rows are gone), a holdout's team beside a mailed reader's, and none
// for a reader who made no team or whose network was one before.
func TestListReengagementCohortEpisodesOutboundTeam(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		// the launch was three days ago, and the teams are made now
		seed := newOutboundResultsSeed(ctx, server.NowUtc().Truncate(24*time.Hour).Add(-3*24*time.Hour))
		before := server.NowUtc()

		mailed := newOutboundResultsReader(t, ctx, "outbound-mailed")
		seed.episodeOf(mailed.networkId, reengagement.OutboundCampaignTeam, "control")
		mailed.makeTeam(t)
		mailed.invite(t, "first@team.example")
		mailed.invite(t, "second@team.example")
		// the invitations' own rows go when they are accepted or expire
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_invite WHERE network_id = $1`, mailed.networkId))
		})

		holdout := newOutboundResultsReader(t, ctx, "outbound-holdout")
		seed.episodeOf(holdout.networkId, reengagement.OutboundCampaignTeam, ExperimentVariantHoldout)
		holdout.makeTeam(t)

		alone := newOutboundResultsReader(t, ctx, "outbound-alone")
		seed.episodeOf(alone.networkId, reengagement.OutboundCampaignTeam, "control")
		server.Tx(ctx, func(tx server.PgTx) {
			addAdminEventInTxAt(ctx, tx, &AdminEvent{
				NetworkId: alone.networkId, ActorKind: AdminEventActorSystem, Action: AdminEventActionTeamCreate,
				TargetKind: AdminEventTargetNetwork, Result: "refused",
			}, seed.at(1))
		})

		// a team before the launch: its log says when
		earlier := newOutboundResultsReader(t, ctx, "outbound-earlier")
		seed.episodeOf(earlier.networkId, reengagement.OutboundCampaignTeam, "control")
		server.Tx(ctx, func(tx server.PgTx) {
			for _, action := range []string{AdminEventActionTeamCreate, AdminEventActionMemberInviteCreate} {
				addAdminEventInTxAt(ctx, tx, &AdminEvent{
					NetworkId: earlier.networkId, ActorKind: AdminEventActorSystem, Action: action,
					TargetKind: AdminEventTargetNetwork, Result: AdminEventResultOk,
				}, seed.at(-10))
			}
		})

		episodes := seed.episodes()
		if len(episodes) != 4 {
			t.Fatalf("%d episodes, want 4", len(episodes))
		}
		settings := reengagement.DefaultResultsSettings()
		for _, c := range []struct {
			name      string
			networkId server.Id
			virtual   bool
			teams     int
			invites   int
		}{
			{"mailed", mailed.networkId, false, 1, 2},
			{"holdout", holdout.networkId, true, 1, 0},
			{"no team", alone.networkId, false, 0, 0},
			{"a team before the launch", earlier.networkId, false, 0, 0},
		} {
			e := episodes[c.networkId]
			if e == nil || e.Facts.Outbound == nil {
				t.Fatalf("%s: no outbound episode", c.name)
			}
			f := e.Facts.Outbound
			if e.Facts.Virtual != c.virtual || len(f.TeamCreatedAts) != c.teams || len(f.TeammateInvitedAts) != c.invites {
				t.Errorf("%s: virtual %t, teams %v, invitations %v; want %t, %d, %d", c.name, e.Facts.Virtual, f.TeamCreatedAts, f.TeammateInvitedAts, c.virtual, c.teams, c.invites)
			}
			for _, at := range f.TeamCreatedAts {
				if at.Before(before.Truncate(time.Microsecond)) {
					t.Errorf("%s: the team was made at %s, before this test", c.name, at)
				}
			}
			if f.Measured != reengagement.OutboundCampaignMeasures(reengagement.OutboundCampaignTeam) {
				t.Errorf("%s: measured %d", c.name, f.Measured)
			}
			o := reengagement.ComputeEpisodeOutcomes(e.Facts, settings, server.NowUtc().Add(30*24*time.Hour))
			if o.Teams21d != (0 < c.teams) || o.TeammatesInvited21d != c.invites || o.Virtual != c.virtual {
				t.Errorf("%s: outcomes %+v", c.name, o)
			}
		}
	})
}

// Mail enablement during the window leaves first Burner address creation
// unavailable for both the mailed and virtual arms, even with MG7 applied.
func TestListReengagementCohortEpisodesOutboundMailEnablement(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		seed := newOutboundResultsSeed(ctx, server.NowUtc().Truncate(24*time.Hour).Add(-3*24*time.Hour))
		mailed := seed.episode(reengagement.OutboundCampaignRelaunch, "control")
		holdout := seed.episode(reengagement.OutboundCampaignRelaunch, ExperimentVariantHoldout)
		server.Tx(ctx, func(tx server.PgTx) {
			for _, networkId := range []server.Id{mailed, holdout} {
				row, _, err := EnableMailInTx(ctx, tx, networkId)
				if err != nil || row == nil || !row.CreateTime.After(seed.at(0)) || row.CreateTime.After(seed.at(14)) {
					t.Fatalf("mail enablement: row %+v, error %v", row, err)
				}
			}
		})

		episodes := seed.episodes()
		for networkId, virtual := range map[server.Id]bool{mailed: false, holdout: true} {
			e := episodes[networkId]
			if e == nil || e.Facts.Outbound == nil {
				t.Fatalf("no outbound episode for virtual=%t", virtual)
			}
			if e.Facts.Outbound.Measured != reengagement.MeasureBotReleased {
				t.Errorf("virtual=%t measured %d, want Bot release reach", virtual, e.Facts.Outbound.Measured)
			}
			o := reengagement.ComputeEpisodeOutcomes(e.Facts, reengagement.DefaultResultsSettings(), server.NowUtc().Add(30*24*time.Hour))
			if o.Measured.Has(reengagement.MeasureBurnerAddress) || o.Virtual != virtual {
				t.Errorf("virtual=%t outcomes %+v", virtual, o)
			}
		}
	})
}
