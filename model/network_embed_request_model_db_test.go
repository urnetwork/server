package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Self-serve Embed over the composed path (network_embed_request_model.go,
// EMBED1.md §7): the network's sign-in token requests a starter pack and
// edits it while pending, the owner approves it with the default offer or
// declines it as bringyourctl does (a dry run, then a commit of its digest),
// and the network accepts the offered terms, which starts the pack. GET
// /network/embed reports each step, each POST answers the same body, and each
// refusal carries its code.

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

func (self *networkEmbedRequestTestNetwork) request(t testing.TB, args *NetworkEmbedRequestArgs) *NetworkEmbedResult {
	t.Helper()
	result, err := RequestNetworkEmbed(args, self.signin)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// A request on a manual clock.
func (self *networkEmbedRequestTestNetwork) requestAt(t testing.TB, args *NetworkEmbedRequestArgs, settings *NetworkEmbedRequestSettings, now time.Time) *NetworkEmbedResult {
	t.Helper()
	result, err := requestNetworkEmbed(args, self.signin, settings, now)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func (self *networkEmbedRequestTestNetwork) accept(t testing.TB, termsVersion string) *NetworkEmbedResult {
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

// A reply that stored what it was asked: no error, with the state.
func networkEmbedRequestTestStored(t testing.TB, result *NetworkEmbedResult) *NetworkEmbed {
	t.Helper()
	if result.Error != nil || result.NetworkEmbed == nil {
		t.Fatalf("refused: %+v %+v", result.Error, result.NetworkEmbed)
	}
	return result.NetworkEmbed
}

// A reply that refused with code, and the state it answers (nil when it
// answers none).
func networkEmbedRequestTestRefused(t testing.TB, result *NetworkEmbedResult, code string) *NetworkEmbed {
	t.Helper()
	if result.Error == nil || result.Error.Code != code || result.Error.Message == "" {
		t.Fatalf("refusal %+v, want code %s", result.Error, code)
	}
	return result.NetworkEmbed
}

// The owner's decision as bringyourctl writes it at now: a dry run, then a
// commit of its digest.
func networkEmbedRequestTestDecideAt(t testing.TB, ctx context.Context, args NetworkEmbedDecisionArgs, now time.Time) *NetworkEmbedDecisionPlan {
	t.Helper()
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

func networkEmbedRequestTestDecide(t testing.TB, ctx context.Context, args NetworkEmbedDecisionArgs) *NetworkEmbedDecisionPlan {
	t.Helper()
	return networkEmbedRequestTestDecideAt(t, ctx, args, server.NowUtc())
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

// The requests a new request replaced, oldest first: their app names,
// statuses, decision times and the times they were replaced.
type networkEmbedRequestTestHistory struct {
	appName      string
	status       string
	decisionTime *time.Time
	archiveTime  time.Time
}

func networkEmbedRequestTestHistories(t testing.TB, ctx context.Context, networkId server.Id) []networkEmbedRequestTestHistory {
	t.Helper()
	histories := []networkEmbedRequestTestHistory{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT app_name, status, decision_time, archive_time FROM embed_request_history WHERE network_id = $1 ORDER BY request_time`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var history networkEmbedRequestTestHistory
				server.Raise(result.Scan(&history.appName, &history.status, &history.decisionTime, &history.archiveTime))
				histories = append(histories, history)
			}
		})
	})
	return histories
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
// notification of it. An invalid edit is refused, naming its field, and
// changes nothing.
func TestNetworkEmbedRequestIsEditableWhilePending(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-edit")
		connect.AssertEqual(t, network.embed(t, ctx).Status, NetworkEmbedStatusNone)

		embed := networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusRequested)
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App")
		connect.AssertEqual(t, embed.Offer == nil && embed.Grant == nil && embed.AcceptedAt == nil && embed.RequestAgainAt == nil, true)
		requestedAt := embed.Request.RequestedAt

		edited := testingEmbedRequestArgs()
		edited.AppName = "Synthetic App 2"
		edited.ExpectedMonthlyUsers = 80_000
		embed = networkEmbedRequestTestStored(t, network.request(t, edited))
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusRequested)
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App 2")
		connect.AssertEqual(t, embed.Request.ExpectedMonthlyUsers, int64(80_000))
		connect.AssertEqual(t, embed.Request.RequestedAt, requestedAt)
		connect.AssertEqual(t, networkEmbedRequestTestNotices(t, ctx, network.networkId), 1)

		invalid := testingEmbedRequestArgs()
		invalid.ExpectedMonthlyUsers = 0
		result := network.request(t, invalid)
		embed = networkEmbedRequestTestRefused(t, result, NetworkEmbedErrorInvalidField)
		connect.AssertEqual(t, result.Error.Field, "expected_monthly_users")
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App 2")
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
		networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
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

		accepted := networkEmbedRequestTestStored(t, network.accept(t, "v1"))
		connect.AssertEqual(t, accepted.Status, NetworkEmbedStatusActive)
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
		// the caller came from 192.0.2.10; the server stores no user address
		connect.AssertEqual(t, acceptances[0].clientIp, "")

		// accepting again changes nothing
		networkEmbedRequestTestRefused(t, network.accept(t, "v1"), NetworkEmbedErrorAlreadyActive)
		connect.AssertEqual(t, len(networkEmbedRequestTestAcceptances(t, ctx, network.networkId)), 1)
		connect.AssertEqual(t, len(testingEmbedGrantBalances(t, ctx, network.networkId)), 1)
	})
}

// Before an approval there is nothing to accept: not_approved, and nothing
// is written.
func TestNetworkEmbedAcceptIsRefusedBeforeApproval(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-early")
		embed := networkEmbedRequestTestRefused(t, network.accept(t, "v1"), NetworkEmbedErrorNotApproved)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusNone)
		networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		embed = networkEmbedRequestTestRefused(t, network.accept(t, "v1"), NetworkEmbedErrorNotApproved)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusRequested)
		connect.AssertEqual(t, GetNetworkEmbedGrant(ctx, network.networkId) == nil, true)
		connect.AssertEqual(t, len(networkEmbedRequestTestAcceptances(t, ctx, network.networkId)), 0)
	})
}

// Only the terms version the offer names is accepted: terms_outdated.
func TestNetworkEmbedAcceptIsRefusedWithAnotherTermsVersion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-version")
		networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		networkEmbedRequestTestApprove(t, ctx, network.networkId)
		for _, termsVersion := range []string{"v0", "", "v2"} {
			embed := networkEmbedRequestTestRefused(t, network.accept(t, termsVersion), NetworkEmbedErrorTermsOutdated)
			connect.AssertEqual(t, embed.Status, NetworkEmbedStatusApproved)
		}
		embed := network.embed(t, ctx)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusApproved)
		connect.AssertEqual(t, embed.Enabled, false)
		connect.AssertEqual(t, GetNetworkEmbedGrant(ctx, network.networkId) == nil, true)
		connect.AssertEqual(t, len(networkEmbedRequestTestAcceptances(t, ctx, network.networkId)), 0)
	})
}

// A declined request reads back as declined with no offer and the time the
// network may request again; it can be neither accepted (not_approved) nor
// requested again before then (decline_cooldown).
func TestNetworkEmbedDecline(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-decline")
		networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		networkEmbedRequestTestApprove(t, ctx, network.networkId)
		decided := networkEmbedRequestTestDecide(t, ctx, NetworkEmbedDecisionArgs{
			NetworkId: network.networkId,
			Action:    NetworkEmbedDecisionDecline,
		})
		embed := network.embed(t, ctx)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusDeclined)
		connect.AssertEqual(t, embed.Offer == nil, true)
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App")
		wantAgainAt := decided.Time.Truncate(time.Microsecond).Add(30 * 24 * time.Hour)
		connect.AssertEqual(t, embed.RequestAgainAt != nil && embed.RequestAgainAt.Equal(wantAgainAt), true)
		networkEmbedRequestTestRefused(t, network.accept(t, "v1"), NetworkEmbedErrorNotApproved)
		embed = networkEmbedRequestTestRefused(t, network.request(t, testingEmbedRequestArgs()), NetworkEmbedErrorDeclineCooldown)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusDeclined)
		connect.AssertEqual(t, embed.RequestAgainAt.Equal(wantAgainAt), true)
		connect.AssertEqual(t, networkEmbedRequestTestNotices(t, ctx, network.networkId), 1)
	})
}

// The decline's cooldown on a manual clock: a request one nanosecond before
// request_again_at is refused with decline_cooldown and changes nothing; at
// request_again_at it starts a fresh pending request, keeps the declined one
// in the history, and owes support its own notification.
func TestNetworkEmbedRequestAgainAfterTheDeclineCooldown(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := DefaultNetworkEmbedRequestSettings()
		connect.AssertEqual(t, settings.DeclineCooldown, 30*24*time.Hour)
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-again")
		requestTime := time.Date(2030, 1, 15, 10, 0, 0, 0, time.UTC)
		declineTime := requestTime.Add(time.Hour)
		againAt := declineTime.Add(settings.DeclineCooldown)

		networkEmbedRequestTestStored(t, network.requestAt(t, testingEmbedRequestArgs(), settings, requestTime))
		networkEmbedRequestTestDecideAt(t, ctx, NetworkEmbedDecisionArgs{
			NetworkId: network.networkId,
			Action:    NetworkEmbedDecisionDecline,
		}, declineTime)
		embed := getNetworkEmbedAt(ctx, network.networkId, settings, declineTime)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusDeclined)
		connect.AssertEqual(t, *embed.RequestAgainAt, againAt)

		again := testingEmbedRequestArgs()
		again.AppName = "Synthetic App Again"
		again.CountryCode = "fr"
		again.ContactEmail = "again@app.synthetic.example"
		embed = networkEmbedRequestTestRefused(t, network.requestAt(t, again, settings, againAt.Add(-time.Nanosecond)), NetworkEmbedErrorDeclineCooldown)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusDeclined)
		connect.AssertEqual(t, *embed.RequestAgainAt, againAt)
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App")
		connect.AssertEqual(t, len(networkEmbedRequestTestHistories(t, ctx, network.networkId)), 0)
		connect.AssertEqual(t, networkEmbedRequestTestNotices(t, ctx, network.networkId), 1)

		embed = networkEmbedRequestTestStored(t, network.requestAt(t, again, settings, againAt))
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusRequested)
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App Again")
		connect.AssertEqual(t, embed.Request.RequestedAt, againAt)
		connect.AssertEqual(t, embed.Offer == nil && embed.RequestAgainAt == nil, true)
		histories := networkEmbedRequestTestHistories(t, ctx, network.networkId)
		connect.AssertEqual(t, len(histories), 1)
		connect.AssertEqual(t, histories[0].appName, "Synthetic App")
		connect.AssertEqual(t, histories[0].status, EmbedRequestDeclined)
		connect.AssertEqual(t, *histories[0].decisionTime, declineTime)
		connect.AssertEqual(t, histories[0].archiveTime, againAt)
		// the replaced request keeps its own country and contact email
		connect.AssertEqual(t, embed.Request.CountryCode, "fr")
		connect.AssertEqual(t, embed.Request.ContactEmail, "again@app.synthetic.example")
		server.Db(ctx, func(conn server.PgConn) {
			var countryCode string
			var contactEmail string
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT country_code, contact_email FROM embed_request_history WHERE network_id = $1`,
				network.networkId,
			).Scan(&countryCode, &contactEmail))
			connect.AssertEqual(t, countryCode, "de")
			connect.AssertEqual(t, contactEmail, "owner@app.synthetic.example")
		})
		connect.AssertEqual(t, networkEmbedRequestTestNotices(t, ctx, network.networkId), 2)
		found := false
		for _, record := range ListNetworkEmbedRequests(ctx, EmbedRequestPending) {
			if record.NetworkId == network.networkId {
				found = true
				connect.AssertEqual(t, record.EarlierRequestCount, 1)
			}
		}
		connect.AssertEqual(t, found, true)
	})
}

// The cooldown is the settings', not a constant: with one hour, a request one
// nanosecond short of it is refused and one at it is stored.
func TestNetworkEmbedDeclineCooldownFollowsTheSettings(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := &NetworkEmbedRequestSettings{DeclineCooldown: time.Hour}
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-cooldown")
		declineTime := time.Date(2030, 2, 1, 8, 0, 0, 0, time.UTC)
		networkEmbedRequestTestStored(t, network.requestAt(t, testingEmbedRequestArgs(), settings, declineTime.Add(-time.Minute)))
		networkEmbedRequestTestDecideAt(t, ctx, NetworkEmbedDecisionArgs{
			NetworkId: network.networkId,
			Action:    NetworkEmbedDecisionDecline,
		}, declineTime)
		embed := networkEmbedRequestTestRefused(t, network.requestAt(t, testingEmbedRequestArgs(), settings, declineTime.Add(time.Hour-time.Nanosecond)), NetworkEmbedErrorDeclineCooldown)
		connect.AssertEqual(t, *embed.RequestAgainAt, declineTime.Add(time.Hour))
		embed = networkEmbedRequestTestStored(t, network.requestAt(t, testingEmbedRequestArgs(), settings, declineTime.Add(time.Hour)))
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusRequested)
	})
}

// Both POSTs answer GET /network/embed's body, refusals included, so the page
// need not read again.
func TestNetworkEmbedPostsAnswerTheFullBody(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-body")
		requested := networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		connect.AssertEqual(t, requested, network.embed(t, ctx))
		networkEmbedRequestTestApprove(t, ctx, network.networkId)
		outdated := networkEmbedRequestTestRefused(t, network.accept(t, "v0"), NetworkEmbedErrorTermsOutdated)
		connect.AssertEqual(t, outdated, network.embed(t, ctx))
		accepted := networkEmbedRequestTestStored(t, network.accept(t, "v1"))
		connect.AssertEqual(t, accepted, network.embed(t, ctx))
		connect.AssertEqual(t, accepted.Status, NetworkEmbedStatusActive)
		connect.AssertEqual(t, accepted.Enabled && accepted.Grant != nil && accepted.Offer != nil && accepted.AcceptedAt != nil, true)
	})
}

// A request while the offer waits for its acceptance is already_approved.
func TestNetworkEmbedRequestIsRefusedWhileApproved(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-approved")
		networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		networkEmbedRequestTestApprove(t, ctx, network.networkId)
		embed := networkEmbedRequestTestRefused(t, network.request(t, testingEmbedRequestArgs()), NetworkEmbedErrorAlreadyApproved)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusApproved)
		connect.AssertEqual(t, embed.Offer != nil, true)
	})
}

// While Embed is active, a request and an acceptance are already_active; once
// the pack's term ends, a request is pack_ended.
func TestNetworkEmbedRequestIsRefusedWhileActiveAndAfterThePackEnded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-active")
		networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		networkEmbedRequestTestApprove(t, ctx, network.networkId)
		networkEmbedRequestTestStored(t, network.accept(t, "v1"))
		embed := networkEmbedRequestTestRefused(t, network.request(t, testingEmbedRequestArgs()), NetworkEmbedErrorAlreadyActive)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusActive)
		networkEmbedRequestTestRefused(t, network.accept(t, "v1"), NetworkEmbedErrorAlreadyActive)

		stop := NetworkEmbedStarterArgs{NetworkId: network.networkId, Action: NetworkEmbedStarterStop}
		now := server.NowUtc()
		plan := PlanNetworkEmbedStarterAt(ctx, stop, now)
		if _, err := CommitNetworkEmbedStarterAt(ctx, stop, plan.Digest, now); err != nil {
			t.Fatal(err)
		}
		embed = networkEmbedRequestTestRefused(t, network.request(t, testingEmbedRequestArgs()), NetworkEmbedErrorPackEnded)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusEnded)
		connect.AssertEqual(t, embed.Grant != nil, true)
	})
}

// Requesting and accepting are the account holder's: an API key and a
// client token are refused with not_sign_in_token, answering no state; GET
// refuses a client token with not_network_token.
func TestNetworkEmbedRequestTakesOnlyTheSignInToken(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-token")
		apiKey := session.Testing_CreateClientSession(ctx, session.NewByJwt(network.networkId, network.userId, "embed-request-token", false, false))
		apiKey.ApiKeyAuthenticated = true
		client := session.Testing_CreateClientSession(ctx, session.NewByJwt(network.networkId, network.userId, "embed-request-token", false, false).Client(server.NewId(), server.NewId()))
		for _, clientSession := range []*session.ClientSession{apiKey, client} {
			result, err := RequestNetworkEmbed(testingEmbedRequestArgs(), clientSession)
			if err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, networkEmbedRequestTestRefused(t, result, NetworkEmbedErrorNotSignInToken) == nil, true)
			accepted, err := AcceptNetworkEmbedTerms(&NetworkEmbedAcceptArgs{TermsVersion: "v1"}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, networkEmbedRequestTestRefused(t, accepted, NetworkEmbedErrorNotSignInToken) == nil, true)
		}
		status, err := GetNetworkEmbedStatus(client)
		if err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, networkEmbedRequestTestRefused(t, status, NetworkEmbedErrorNotNetworkToken) == nil, true)
		connect.AssertEqual(t, network.embed(t, ctx).Status, NetworkEmbedStatusNone)
		connect.AssertEqual(t, networkEmbedRequestTestNotices(t, ctx, network.networkId), 0)
	})
}

// A request made before the country and the contact email reads back with
// both empty and can't be approved; an edit must name them, and then it can.
func TestNetworkEmbedRequestWithoutACountryStaysReadable(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-earlier")
		networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE embed_request SET country_code = '', contact_email = '' WHERE network_id = $1`,
				network.networkId,
			))
		})

		embed := network.embed(t, ctx)
		connect.AssertEqual(t, embed.Status, NetworkEmbedStatusRequested)
		connect.AssertEqual(t, embed.Request.AppName, "Synthetic App")
		connect.AssertEqual(t, embed.Request.CountryCode, "")
		connect.AssertEqual(t, embed.Request.ContactEmail, "")
		connect.AssertEqual(t, GetNetworkEmbedRequestCountryCode(ctx, network.networkId), "")
		approve := NetworkEmbedDecisionArgs{
			NetworkId:        network.networkId,
			Action:           NetworkEmbedDecisionApprove,
			ClientLimit:      DefaultEmbedOfferClientLimit,
			MonthlyByteCount: DefaultEmbedOfferMonthlyByteCount,
			Months:           DefaultEmbedOfferMonths,
		}
		plan := PlanNetworkEmbedDecisionAt(ctx, approve, server.NowUtc())
		connect.AssertEqual(t, len(plan.Refusals), 1)
		connect.AssertEqual(t, plan.Digest, "")

		old := testingEmbedRequestArgs()
		old.CountryCode = ""
		old.ContactEmail = ""
		result := network.request(t, old)
		networkEmbedRequestTestRefused(t, result, NetworkEmbedErrorInvalidField)
		connect.AssertEqual(t, result.Error.Field, "country_code")

		embed = networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		connect.AssertEqual(t, embed.Request.CountryCode, "de")
		connect.AssertEqual(t, embed.Request.ContactEmail, "owner@app.synthetic.example")
		connect.AssertEqual(t, GetNetworkEmbedRequestCountryCode(ctx, network.networkId), "de")
		networkEmbedRequestTestApprove(t, ctx, network.networkId)
	})
}

// A database at the head before the country and contact email, as a running
// release left it, takes them by migrating, and then stores and reads a
// request.
func TestNetworkEmbedRequestOnAnUpgradedDatabase(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		columns := func() (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT COUNT(*) FROM information_schema.columns
						WHERE table_name IN ('embed_request', 'embed_request_history')
						AND column_name IN ('country_code', 'contact_email')`,
				).Scan(&count))
			})
			return
		}
		server.ApplyDbMigrationsUpTo(ctx, 1094)
		connect.AssertEqual(t, columns(), 0)
		server.ApplyDbMigrations(ctx)
		connect.AssertEqual(t, columns(), 4)

		network := newNetworkEmbedRequestTestNetwork(t, ctx, "embed-request-upgraded")
		embed := networkEmbedRequestTestStored(t, network.request(t, testingEmbedRequestArgs()))
		connect.AssertEqual(t, embed.Request.CountryCode, "de")
		connect.AssertEqual(t, network.embed(t, ctx).Request.ContactEmail, "owner@app.synthetic.example")
	})
}
