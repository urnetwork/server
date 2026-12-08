package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// Self-serve Embed over the composed path (network_embed_request_model.go,
// EMBED1.md §7): the network's sign-in token requests a starter pack and
// edits it while pending, the owner approves it with the default offer or
// declines it as bringyourctl does (a dry run, then a commit of its digest),
// and the network accepts the offered terms, which starts the pack. GET
// /network/embed reports each step.

// A network with its sign-in token, as the Account → Embed page holds it.
type networkEmbedRequestTestNetwork struct {
	networkId server.Id
	userId    server.Id
	signin    *session.ClientSession
}

func newNetworkEmbedRequestTestNetwork(t testing.TB, ctx context.Context, name string) *networkEmbedRequestTestNetwork {
	t.Helper()
	networkId, userId := server.NewId(), server.NewId()
	Testing_CreateNetwork(ctx, networkId, name, userId)
	signin := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, name, false, false))
	signin.ClientAddress = "192.0.2.10:443"
	return &networkEmbedRequestTestNetwork{
		networkId: networkId,
		userId:    userId,
		signin:    signin,
	}
}

func (self *networkEmbedRequestTestNetwork) request(t testing.TB, args *NetworkEmbedRequestArgs) *NetworkEmbedRequestResult {
	t.Helper()
	result, err := RequestNetworkEmbed(args, self.signin)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func (self *networkEmbedRequestTestNetwork) accept(t testing.TB, termsVersion string) *NetworkEmbedAcceptResult {
	t.Helper()
	result, err := AcceptNetworkEmbedTerms(&NetworkEmbedAcceptArgs{TermsVersion: termsVersion}, self.signin)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func (self *networkEmbedRequestTestNetwork) embed(t testing.TB, ctx context.Context) *NetworkEmbed {
	t.Helper()
	result, err := GetNetworkEmbedStatus(self.signin)
	if err != nil || result.Error != nil || result.NetworkEmbed == nil {
		t.Fatalf("GET /network/embed: %+v %v", result, err)
	}
	return result.NetworkEmbed
}

// The owner's decision as bringyourctl writes it: a dry run, then a commit of
// its digest.
func networkEmbedRequestTestDecide(t testing.TB, ctx context.Context, args NetworkEmbedDecisionArgs) *NetworkEmbedDecisionPlan {
	t.Helper()
	now := server.NowUtc()
	plan := PlanNetworkEmbedDecisionAt(ctx, args, now)
	if 0 < len(plan.Refusals) {
		t.Fatal("the decision's dry run refused", plan.Refusals)
	}
	committed, err := CommitNetworkEmbedDecisionAt(ctx, args, plan.Digest, now)
	if err != nil || !committed.Committed {
		t.Fatal("the decision's commit", err, committed)
	}
	return committed
}

func networkEmbedRequestTestApprove(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	networkEmbedRequestTestDecide(t, ctx, NetworkEmbedDecisionArgs{
		NetworkId:        networkId,
		Action:           NetworkEmbedDecisionApprove,
		ClientLimit:      DefaultEmbedOfferClientLimit,
		MonthlyByteCount: DefaultEmbedOfferMonthlyByteCount,
		Months:           DefaultEmbedOfferMonths,
	})
}

// The notifications support holds for the network's requests.
func networkEmbedRequestTestNotices(t testing.TB, ctx context.Context, networkId server.Id) (count int) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM account_message_outbox WHERE network_id = $1 AND template_name = $2 AND user_auth = $3`,
			networkId,
			EmbedRequestTemplateName,
			EmbedRequestNotifyAddress,
		).Scan(&count))
	})
	return
}

// The acceptances the network recorded: their versions, hashes, users and
// addresses.
type networkEmbedRequestTestAcceptance struct {
	userId       server.Id
	termsVersion string
	termsSha256  string
	acceptTime   time.Time
	clientIp     string
}

func networkEmbedRequestTestAcceptances(t testing.TB, ctx context.Context, networkId server.Id) []networkEmbedRequestTestAcceptance {
	t.Helper()
	acceptances := []networkEmbedRequestTestAcceptance{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT user_id, terms_version, terms_sha256, accept_time, client_ip FROM embed_terms_acceptance WHERE network_id = $1 ORDER BY accept_time`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var acceptance networkEmbedRequestTestAcceptance
				server.Raise(result.Scan(&acceptance.userId, &acceptance.termsVersion, &acceptance.termsSha256, &acceptance.acceptTime, &acceptance.clientIp))
				acceptances = append(acceptances, acceptance)
			}
		})
	})
	return acceptances
}

// A request reads back as requested and stays editable while pending: an
// edit changes its fields and keeps its time, and support holds one
// notification of it.
func TestNetworkEmbedRequestIsEditableWhilePending(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-edit")
		connect.AssertEqual(t, network.embed(t, ctx).Status, NetworkEmbedStatusNone)

		result := network.request(t, testingEmbedRequestArgs())
		connect.AssertEqual(t, *result, NetworkEmbedRequestResult{Status: NetworkEmbedStatusRequested})
		embed := network.embed(t, ctx)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusRequested)
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App")
		connect.AssertEqual(t, embed.Offer == nil && embed.Grant == nil && embed.AcceptedAt == nil, true)
		requestedAt := embed.Request.RequestedAt

		edited := testingEmbedRequestArgs()
		edited.AppName = "Synthetic App 2"
		edited.ExpectedMonthlyUsers = 80_000
		result = network.request(t, edited)
		connect.AssertEqual(t, *result, NetworkEmbedRequestResult{Status: NetworkEmbedStatusRequested})
		embed = network.embed(t, ctx)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusRequested)
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App 2")
		connect.AssertEqual(t, embed.Request.ExpectedMonthlyUsers, int64(80_000))
		connect.AssertEqual(t, embed.Request.RequestedAt, requestedAt)
		connect.AssertEqual(t, networkEmbedRequestTestNotices(t, ctx, network.networkId), 1)

		// an invalid edit is refused and changes nothing
		invalid := testingEmbedRequestArgs()
		invalid.ExpectedMonthlyUsers = 0
		if result := network.request(t, invalid); result.Error == nil || result.Status != "" {
			t.Fatal("an invalid edit was stored", result)
		}
		connect.AssertEqual(t, network.embed(t, ctx).Request.AppName, "Synthetic App 2")
	})
}

// An approval offers the default pack, and accepting its terms starts it in
// one transaction: Embed on, the client allowance of 100,000, 10 TB a month
// for a term of at least 3 full months with this month granted, and the
// acceptance recorded with the exact terms' hash, the user and the address.
func TestNetworkEmbedApproveThenAcceptStartsThePack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-accept")
		network.request(t, testingEmbedRequestArgs())
		networkEmbedRequestTestApprove(t, ctx, network.networkId)

		embed := network.embed(t, ctx)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusApproved)
		connect.AssertEqual(t, embed.Enabled, false)
		markdown, _ := EmbedTermsMarkdown("v1")
		connect.AssertEqual(t, *embed.Offer, NetworkEmbedOffer{
			ClientLimit:   100_000,
			MonthlyBytes:  10_000_000_000_000,
			Months:        3,
			TermsVersion:  "v1",
			TermsMarkdown: markdown,
		})

		accepted := network.accept(t, "v1")
		if accepted.Error != nil || accepted.Status != NetworkEmbedStatusActive || accepted.Grant == nil {
			t.Fatalf("accept: %+v", accepted)
		}
		grant := GetNetworkEmbedGrant(ctx, network.networkId)
		if grant == nil {
			t.Fatal("the acceptance wrote no monthly allowance")
		}
		connect.AssertEqual(t, grant.MonthlyByteCount, ByteCount(10_000_000_000_000))
		connect.AssertEqual(t, grant.EndTime, NetworkEmbedAcceptedTermEnd(grant.StartTime, 3))
		connect.AssertEqual(t, grant.BalanceId != nil, true)
		balances := testingEmbedGrantBalances(t, ctx, network.networkId)
		connect.AssertEqual(t, len(balances), 1)
		connect.AssertEqual(t, balances[0].startBalanceByteCount, ByteCount(10_000_000_000_000))
		connect.AssertEqual(t, *accepted.Grant, NetworkEmbedGrantSummary{
			StartTime:          grant.StartTime,
			EndTime:            grant.EndTime,
			ClientLimit:        100_000,
			MonthlyBytes:       10_000_000_000_000,
			UsedBytesThisMonth: 0,
			ActiveClients:      0,
		})

		embed = network.embed(t, ctx)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusActive)
		connect.AssertEqual(t, embed.Enabled, true)
		connect.AssertEqual(t, embed.ClientLimit, 100_000)
		connect.AssertEqual(t, *embed.Grant, *accepted.Grant)
		connect.AssertEqual(t, embed.AcceptedAt != nil && embed.AcceptedAt.Equal(grant.StartTime), true)

		acceptances := networkEmbedRequestTestAcceptances(t, ctx, network.networkId)
		connect.AssertEqual(t, len(acceptances), 1)
		connect.AssertEqual(t, acceptances[0].userId, network.userId)
		connect.AssertEqual(t, acceptances[0].termsVersion, "v1")
		connect.AssertEqual(t, acceptances[0].termsSha256, EmbedTermsSha256(markdown))
		connect.AssertEqual(t, acceptances[0].clientIp, "192.0.2.10")

		// accepting again changes nothing
		if again := network.accept(t, "v1"); again.Error == nil {
			t.Fatal("a second acceptance was taken", again)
		}
		connect.AssertEqual(t, len(networkEmbedRequestTestAcceptances(t, ctx, network.networkId)), 1)
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, network.networkId)), 1)
	})
}

// Before an approval there is nothing to accept: the acceptance is refused
// and writes nothing.
func TestNetworkEmbedAcceptIsRefusedBeforeApproval(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-early")
		if result := network.accept(t, "v1"); result.Error == nil || result.Status != "" {
			t.Fatal("an acceptance without a request", result)
		}
		network.request(t, testingEmbedRequestArgs())
		if result := network.accept(t, "v1"); result.Error == nil || result.Status != "" {
			t.Fatal("an acceptance of a pending request", result)
		}
		connect.AssertEqual(t, network.embed(t, ctx).Status, NetworkEmbedStatusRequested)
		connect.AssertEqual(t, GetNetworkEmbedGrant(ctx, network.networkId) == nil, true)
		connect.AssertEqual(t, len(networkEmbedRequestTestAcceptances(t, ctx, network.networkId)), 0)
	})
}

// Only the terms version the offer names is accepted.
func TestNetworkEmbedAcceptIsRefusedWithAnotherTermsVersion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-version")
		network.request(t, testingEmbedRequestArgs())
		networkEmbedRequestTestApprove(t, ctx, network.networkId)
		for _, termsVersion := range []string{"v0", "", "v2"} {
			if result := network.accept(t, termsVersion); result.Error == nil || result.Status != "" {
				t.Fatalf("terms %q were accepted: %+v", termsVersion, result)
			}
		}
		embed := network.embed(t, ctx)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusApproved)
		connect.AssertEqual(t, embed.Enabled, false)
		connect.AssertEqual(t, GetNetworkEmbedGrant(ctx, network.networkId) == nil, true)
		connect.AssertEqual(t, len(networkEmbedRequestTestAcceptances(t, ctx, network.networkId)), 0)
	})
}

// A declined request reads back as declined with no offer; it can be neither
// accepted nor requested again.
func TestNetworkEmbedDecline(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-decline")
		network.request(t, testingEmbedRequestArgs())
		networkEmbedRequestTestApprove(t, ctx, network.networkId)
		networkEmbedRequestTestDecide(t, ctx, NetworkEmbedDecisionArgs{
			NetworkId: network.networkId,
			Action:    NetworkEmbedDecisionDecline,
		})
		embed := network.embed(t, ctx)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusDeclined)
		connect.AssertEqual(t, embed.Offer == nil, true)
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App")
		if result := network.accept(t, "v1"); result.Error == nil {
			t.Fatal("a declined request was accepted", result)
		}
		if result := network.request(t, testingEmbedRequestArgs()); result.Error == nil || result.Status != "" {
			t.Fatal("a declined network requested again", result)
		}
		connect.AssertEqual(t, network.embed(t, ctx).Status, NetworkEmbedStatusDeclined)
		connect.AssertEqual(t, networkEmbedRequestTestNotices(t, ctx, network.networkId), 1)
	})
}

// Requesting and accepting are the account holder's: an API key and a
// client token are refused.
func TestNetworkEmbedRequestTakesOnlyTheSignInToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-token")
		apiKey := session.Testing_CreateClientSession(ctx, session.NewByJwt(network.networkId, network.userId, "embed-request-token", false, false))
		apiKey.ApiKeyAuthenticated = true
		client := session.Testing_CreateClientSession(ctx, session.NewByJwt(network.networkId, network.userId, "embed-request-token", false, false).Client(server.NewId(), server.NewId()))
		for _, clientSession := range []*session.ClientSession{apiKey, client} {
			result, err := RequestNetworkEmbed(testingEmbedRequestArgs(), clientSession)
			if err != nil || result.Error == nil || result.Status != "" {
				t.Fatal("a request without the sign-in token", result, err)
			}
			accepted, err := AcceptNetworkEmbedTerms(&NetworkEmbedAcceptArgs{TermsVersion: "v1"}, clientSession)
			if err != nil || accepted.Error == nil || accepted.Status != "" {
				t.Fatal("an acceptance without the sign-in token", accepted, err)
			}
		}
		connect.AssertEqual(t, network.embed(t, ctx).Status, NetworkEmbedStatusNone)
		connect.AssertEqual(t, networkEmbedRequestTestNotices(t, ctx, network.networkId), 0)
	})
}
