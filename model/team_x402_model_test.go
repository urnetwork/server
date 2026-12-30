//go:build sidecar_pending

package model

// AGENT-3 and AGENT-6's lapse, as the model holds them (sidecar DESIGN-MCP.md
// §51.8; team_x402_model.go): an agent-only network buys a Team month by x402
// and becomes a Team of one in place, prepaid, with no subscription, credit line
// or usage billing; a further seat; the renewal notice; the lapse; and the
// refusals that keep a card Team and a person's network as they are.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The Team's x402 prices as UI-16 sets them: $10 for three seats, $10 a seat.
func testingSetTeamX402Config() func() {
	restoreConfig := testingSetTeamProConfig()
	restorePrices := Testing_SetTeamX402Prices(&TeamX402Prices{MonthUsd: 10, SeatUsd: 10, IncludedSeats: 3})
	return func() {
		restorePrices()
		restoreConfig()
	}
}

// Marks networks agent-only for the test.
func testingTeamX402AgentOnly(networkIds ...server.Id) func() {
	agentOnly := map[server.Id]bool{}
	for _, networkId := range networkIds {
		agentOnly[networkId] = true
	}
	return Testing_SetTeamX402AgentOnly(func(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
		return agentOnly[networkId]
	})
}

// Grants a month as main's x402 grant does: under the network's payment lock, in a
// ReadCommitted transaction (the paid Pro days that the month covers are added in no
// other), then the tier refreshed after commit.
func testingGrantTeamX402Month(t testing.TB, ctx context.Context, networkId server.Id, transactionId string, now time.Time) (start time.Time, end time.Time, returnErr error) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(LockPaymentNetworkInTx(tx, ctx, networkId))
		start, end, returnErr = GrantTeamX402MonthInTx(ctx, tx, networkId, transactionId, GetTeamX402Prices(), UsdToNanoCents(10), now)
	}, server.TxReadCommitted)
	UpdateProNetwork(ctx, networkId)
	return
}

func testingGrantTeamX402Seat(t testing.TB, ctx context.Context, networkId server.Id, transactionId string, now time.Time) (returnErr error) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(LockPaymentNetworkInTx(tx, ctx, networkId))
		_, _, returnErr = GrantTeamX402SeatInTx(ctx, tx, networkId, transactionId, now)
	}, server.TxReadCommitted)
	return
}

func testingCountRows(t testing.TB, ctx context.Context, sql string, args ...any) (count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&count))
	})
	return
}

// AGENT-3, steps 1 and 2: the first x402 month makes an agent-only network a
// Team in place, its account the first Owner; the period's team grant confers
// the Team tier and Pro for exactly 30 days, with no credit line and no card
// subscription; the renewal job never extends it; a further seat adds to the
// paid seats; a month bought while one is live starts where it ends.
func TestTeamX402MonthMakesAnAgentOnlyNetworkATeamOfOne(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		pop := Testing_SetEscrowDrawOrder(true)
		defer pop()

		networkId, userId, _, clientSession := testTeamPersonalNetwork(t, ctx, "agent")
		defer testingTeamX402AgentOnly(networkId)()
		connect.AssertEqual(t, NetworkTierOf(ctx, networkId), NetworkTierFree)
		connect.AssertEqual(t, GetTeamPlan(ctx, networkId, server.NowUtc()).Live, false)

		now := server.NowUtc()
		start, end, err := testingGrantTeamX402Month(t, ctx, networkId, "x402-tx-month-1", now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, end.Sub(start), TeamX402PeriodDuration)

		// converted in place: the owner of record holds the network, the
		// agent's account its first Owner under its own id
		connect.AssertNotEqual(t, GetNetworkTeam(ctx, networkId), (*NetworkTeam)(nil))
		var adminUserId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, networkId).Scan(&adminUserId))
		})
		connect.AssertNotEqual(t, adminUserId, userId)
		var member *NetworkMember
		server.Db(ctx, func(conn server.PgConn) {
			member = getNetworkMemberWithQuery(ctx, conn, userId)
		})
		connect.AssertNotEqual(t, member, (*NetworkMember)(nil))
		connect.AssertEqual(t, member.NetworkId, networkId)
		connect.AssertEqual(t, member.Role, NetworkMemberRoleOwner)
		connect.AssertEqual(t, testingCountRows(t, ctx, `SELECT count(*) FROM network_admin_event WHERE network_id = $1 AND action = $2 AND actor_kind = $3`, networkId, AdminEventActionTeamCreate, AdminEventActorSystem), 1)

		// the Team tier and Pro, for exactly the month
		connect.AssertEqual(t, NetworkTierOf(ctx, networkId), NetworkTierTeam)
		connect.AssertEqual(t, IsProNetwork(ctx, networkId), true)
		balances := testingTeamBalances(t, ctx, networkId)
		teamGrants := 0
		for _, balance := range balances {
			if balance.grantKind != nil && *balance.grantKind == GrantKindTeamCredit {
				t.Fatalf("a prepaid Team has no credit line")
			}
			if balance.grantKind != nil && *balance.grantKind == GrantKindTeam {
				teamGrants += 1
				connect.AssertEqual(t, *balance.tier, string(NetworkTierTeam))
				connect.AssertEqual(t, balance.endTime.UTC(), end.UTC().Truncate(time.Microsecond))
			}
		}
		connect.AssertEqual(t, teamGrants, 1)

		// prepaid: no subscription row, so no meter reports and no renewal
		connect.AssertEqual(t, testingCountRows(t, ctx, `SELECT count(*) FROM team_subscription WHERE network_id = $1`, networkId), 0)
		connect.AssertEqual(t, testingCountRows(t, ctx, `SELECT count(*) FROM subscription_renewal WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4`, networkId, SubscriptionTypeTeam, SubscriptionMarketX402, "x402-tx-month-1"), 1)
		for _, grant := range RefreshTeamTransferBalances(ctx, end.Add(time.Hour)) {
			if grant.NetworkId == networkId {
				t.Fatalf("the card renewal job extended an x402 month")
			}
		}

		plan := GetTeamPlan(ctx, networkId, now.Add(time.Minute))
		connect.AssertEqual(t, plan.Live, true)
		connect.AssertEqual(t, plan.Market, SubscriptionMarketX402)
		connect.AssertEqual(t, plan.Seats, 3)
		connect.AssertEqual(t, plan.RenewNotice, (*TeamRenewNotice)(nil))

		// two further seats' months, bought in the same microsecond: neither
		// overwrites the other
		connect.AssertEqual(t, testingGrantTeamX402Seat(t, ctx, networkId, "x402-tx-seat-1", now), nil)
		connect.AssertEqual(t, testingGrantTeamX402Seat(t, ctx, networkId, "x402-tx-seat-2", now), nil)
		connect.AssertEqual(t, GetTeamPlan(ctx, networkId, now.Add(2*time.Minute)).Seats, 5)
		ownerByJwt := *clientSession.ByJwt
		ownerByJwt.MemberId = &userId
		settings, err := GetNetworkTeamSettings(session.Testing_CreateClientSession(ctx, &ownerByJwt))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, settings.Seats.Paid, int64(5))

		// the next month, bought while this one is live, starts where it ends
		nextStart, nextEnd, err := testingGrantTeamX402Month(t, ctx, networkId, "x402-tx-month-2", now.Add(3*time.Minute))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, nextStart.UTC(), end.UTC().Truncate(time.Microsecond))
		plan = GetTeamPlan(ctx, networkId, now.Add(3*time.Minute))
		connect.AssertEqual(t, plan.EndTime.UTC(), nextEnd.UTC())
		// the second month bought no second conversion
		connect.AssertEqual(t, testingCountRows(t, ctx, `SELECT count(*) FROM network_admin_event WHERE network_id = $1 AND action = $2`, networkId, AdminEventActionTeamCreate), 1)
	})
}

// AGENT-3, step 3, and AGENT-6, step 3: from three days before the end each
// call can name the date and the sku; at the end the network returns to its
// earlier plan, and a running MCP enclave may run on for 24 hours.
func TestTeamX402MonthNoticeAndLapse(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()

		networkId, _, _, _ := testTeamPersonalNetwork(t, ctx, "agent-lapse")
		defer testingTeamX402AgentOnly(networkId)()

		// bought 30 days and an hour ago: ended an hour ago
		now := server.NowUtc()
		bought := now.Add(-TeamX402PeriodDuration - time.Hour)
		_, end, err := testingGrantTeamX402Month(t, ctx, networkId, "x402-tx-lapse", bought)
		connect.AssertEqual(t, err, nil)

		notice := GetTeamPlan(ctx, networkId, end.Add(-2*24*time.Hour))
		connect.AssertEqual(t, notice.Live, true)
		connect.AssertNotEqual(t, notice.RenewNotice, (*TeamRenewNotice)(nil))
		connect.AssertEqual(t, notice.RenewNotice.SkuId, TeamX402SkuMonth)
		connect.AssertEqual(t, notice.RenewNotice.EndTime.UTC(), end.UTC().Truncate(time.Microsecond))
		connect.AssertEqual(t, GetTeamPlan(ctx, networkId, end.Add(-4*24*time.Hour)).RenewNotice, (*TeamRenewNotice)(nil))

		// the earlier plan: no grace past the prepaid end
		connect.AssertEqual(t, NetworkTierOfFresh(ctx, networkId), NetworkTierFree)
		connect.AssertEqual(t, IsProNetworkFresh(ctx, networkId), false)
		lapsed := GetTeamPlan(ctx, networkId, now)
		connect.AssertEqual(t, lapsed.Live, false)
		connect.AssertEqual(t, lapsed.EnclaveMayRun(now), true)
		connect.AssertEqual(t, lapsed.EnclaveMayRun(end.Add(TeamLapseEnclaveGrace+time.Minute)), false)
		// the network stays a Team, with its members and data, on the earlier plan's caps
		connect.AssertNotEqual(t, GetNetworkTeam(ctx, networkId), (*NetworkTeam)(nil))
	})
}

// What an x402 Team month is refused: a network with a person that is no
// Team, a seat with no live month, and a Team whose card subscription is live,
// which is unaffected. A Team made by team-create takes the month as it is.
func TestTeamX402Refusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		pop := Testing_SetEscrowDrawOrder(true)
		defer pop()
		defer testingTeamX402AgentOnly()()
		now := server.NowUtc()

		// a person's network: only its owner's team-create makes it a Team
		personNetworkId, personUserId, _, _ := testTeamPersonalNetwork(t, ctx, "person")
		_, _, err := testingGrantTeamX402Month(t, ctx, personNetworkId, "x402-tx-person", now)
		connect.AssertEqual(t, err, ErrTeamX402NotTeam)
		connect.AssertEqual(t, GetNetworkTeam(ctx, personNetworkId), (*NetworkTeam)(nil))
		var adminUserId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, personNetworkId).Scan(&adminUserId))
		})
		connect.AssertEqual(t, adminUserId, personUserId)

		// a seat needs a live month
		teamNetworkId := testingCreateTeamNetwork(t, ctx)
		connect.AssertEqual(t, testingGrantTeamX402Seat(t, ctx, teamNetworkId, "x402-tx-early-seat", now), ErrTeamX402NotLive)
		// a Team team-create made takes the month, with no second conversion
		_, _, err = testingGrantTeamX402Month(t, ctx, teamNetworkId, "x402-tx-team", now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, NetworkTierOf(ctx, teamNetworkId), NetworkTierTeam)
		connect.AssertEqual(t, testingCountRows(t, ctx, `SELECT count(*) FROM network_admin_event WHERE network_id = $1 AND action = $2`, teamNetworkId, AdminEventActionTeamCreate), 0)

		// a card Team renews by its subscription, and x402 sells it nothing
		cardNetworkId := testingCreateTeamNetwork(t, ctx)
		start, end := testingTeamPeriod()
		testingAddTeamSubscription(t, ctx, cardNetworkId, end, start)
		testingAddTeamGrant(t, ctx, cardNetworkId, start, end)
		_, _, err = testingGrantTeamX402Month(t, ctx, cardNetworkId, "x402-tx-card", now)
		connect.AssertEqual(t, err, ErrTeamX402CardSubscription)
		connect.AssertEqual(t, testingGrantTeamX402Seat(t, ctx, cardNetworkId, "x402-tx-card-seat", now), ErrTeamX402CardSubscription)
		connect.AssertEqual(t, testingCountRows(t, ctx, `SELECT count(*) FROM subscription_renewal WHERE network_id = $1 AND market = $2`, cardNetworkId, SubscriptionMarketX402), 0)
		connect.AssertEqual(t, NetworkTierOf(ctx, cardNetworkId), NetworkTierTeam)
	})
}

// CheckTeamX402Purchase, which is asked before any payment, refuses what the grant would refuse
// after the payment settled, and nothing else.
func TestCheckTeamX402PurchaseRefusesWhatTheGrantWould(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		pop := Testing_SetEscrowDrawOrder(true)
		defer pop()

		personNetworkId, _, _, _ := testTeamPersonalNetwork(t, ctx, "person")
		agentNetworkId, _, _, _ := testTeamPersonalNetwork(t, ctx, "agent")
		defer testingTeamX402AgentOnly(agentNetworkId)()

		now := server.NowUtc()
		connect.AssertEqual(t, CheckTeamX402Purchase(ctx, personNetworkId, false, now), ErrTeamX402NotTeam)
		for _, networkId := range []server.Id{personNetworkId, agentNetworkId} {
			connect.AssertEqual(t, CheckTeamX402Purchase(ctx, networkId, true, now), ErrTeamX402NotLive)
		}

		connect.AssertEqual(t, CheckTeamX402Purchase(ctx, agentNetworkId, false, now), nil)
		_, _, err := testingGrantTeamX402Month(t, ctx, agentNetworkId, "x402-tx-checked-month", now)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, CheckTeamX402Purchase(ctx, agentNetworkId, false, now), nil)
		connect.AssertEqual(t, CheckTeamX402Purchase(ctx, agentNetworkId, true, now), nil)
	})
}

// A Team month bought before this server linked Teams, on a person's network that never becomes a
// Team: it keeps, to its end, the live month, its seats, Pro and Pro's data, and it takes a further
// seat as it did. Only its next month needs a Team, which is said before any payment.
func TestTeamX402MonthBoughtBeforeTeamsKeepsWhatItGave(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		pop := Testing_SetEscrowDrawOrder(true)
		defer pop()
		defer testingTeamX402AgentOnly()()
		networkId, _, _, _ := testTeamPersonalNetwork(t, ctx, "person")
		connect.AssertEqual(t, NetworkTierOf(ctx, networkId), NetworkTierFree)

		now := server.NowUtc()
		var end time.Time
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(LockPaymentNetworkInTx(tx, ctx, networkId))
			var err error
			_, end, err = grantTeamX402MonthBeforeTeamsInTx(ctx, tx, networkId, "x402-tx-before-teams", GetTeamX402Prices(), UsdToNanoCents(10), now)
			server.Raise(err)
		})
		UpdateProNetwork(ctx, networkId)

		plan := GetTeamPlan(ctx, networkId, server.NowUtc())
		connect.AssertEqual(t, plan.Live, true)
		connect.AssertEqual(t, plan.Seats, 3)
		connect.AssertEqual(t, IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, NetworkTierOf(ctx, networkId), NetworkTierPro)

		connect.AssertEqual(t, CheckTeamX402Purchase(ctx, networkId, true, server.NowUtc()), nil)
		connect.AssertEqual(t, testingGrantTeamX402Seat(t, ctx, networkId, "x402-tx-before-teams-seat", server.NowUtc()), nil)
		connect.AssertEqual(t, GetTeamPlan(ctx, networkId, server.NowUtc()).Seats, 4)

		connect.AssertEqual(t, CheckTeamX402Purchase(ctx, networkId, false, server.NowUtc()), ErrTeamX402NotTeam)
		connect.AssertEqual(t, GetNetworkTeam(ctx, networkId), (*NetworkTeam)(nil))
		connect.AssertEqual(t, GetTeamPlan(ctx, networkId, end.Add(-time.Minute)).Live, true)
		connect.AssertEqual(t, GetTeamPlan(ctx, networkId, end.Add(time.Minute)).Live, false)
	})
}

// A Team month or a seat whose payment has settled is granted whatever the network is: where the
// Team's grant refuses it, it gives what one bought before Teams gives. The refusals before a
// payment stay (TestTeamX402Refusals).
func TestTeamX402SettledPaymentIsNeverForNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer testingSetTeamX402Config()()
		pop := Testing_SetEscrowDrawOrder(true)
		defer pop()
		defer testingTeamX402AgentOnly()()

		grant := func(networkId server.Id, transactionId string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.Raise(LockPaymentNetworkInTx(tx, ctx, networkId))
				_, _, err := GrantSettledTeamX402MonthInTx(ctx, tx, networkId, transactionId, GetTeamX402Prices(), UsdToNanoCents(10), server.NowUtc())
				server.Raise(err)
				_, _, err = GrantSettledTeamX402SeatInTx(ctx, tx, networkId, transactionId+"-seat", server.NowUtc())
				server.Raise(err)
			})
			UpdateProNetwork(ctx, networkId)
		}

		personNetworkId, _, _, _ := testTeamPersonalNetwork(t, ctx, "person")
		grant(personNetworkId, "x402-tx-settled-person")
		plan := GetTeamPlan(ctx, personNetworkId, server.NowUtc())
		connect.AssertEqual(t, plan.Live, true)
		connect.AssertEqual(t, plan.Seats, 4)
		connect.AssertEqual(t, IsProNetwork(ctx, personNetworkId), true)
		connect.AssertEqual(t, GetNetworkTeam(ctx, personNetworkId), (*NetworkTeam)(nil))

		// a Team that pays by card keeps its own plan beside the month
		cardNetworkId := testingCreateTeamNetwork(t, ctx)
		start, end := testingTeamPeriod()
		testingAddTeamSubscription(t, ctx, cardNetworkId, end, start)
		testingAddTeamGrant(t, ctx, cardNetworkId, start, end)
		grant(cardNetworkId, "x402-tx-settled-card")
		connect.AssertEqual(t, GetTeamPlan(ctx, cardNetworkId, server.NowUtc()).Seats, 4)
		connect.AssertEqual(t, NetworkTierOf(ctx, cardNetworkId), NetworkTierTeam)
	})
}
