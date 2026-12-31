package controller

// One-click unsubscribe against the local test database: a POST of a link
// records the opt-out of its stream for its recipient at once, and the sender
// honours it, while a forged link, a link for another address and a link for
// the other stream change nothing. The SES calls go to a local stand-in
// endpoint.

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A network signed in with an email, with product updates on as the sign-up
// switch set them.
func emailUnsubscribeDbTestNetwork(t testing.TB, label string) (networkId server.Id, userAuth string) {
	t.Helper()
	ctx := t.Context()
	networkId = server.NewId()
	userAuth = model.Testing_CreateNetwork(ctx, networkId, label+"-"+networkId.String(), server.NewId())
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO account_preferences (network_id, product_updates, product_updates_source, product_updates_source_time)
				VALUES ($1, true, 'signup_switch', $2)
			`,
			networkId,
			server.NowUtc().AddDate(0, -1, 0),
		))
	})
	return
}

// A token the deployment's keys sign for the stream, the network and the
// address.
func emailUnsubscribeDbTestToken(t testing.TB, stream EmailUnsubscribeStream, networkId server.Id, userAuth string) string {
	t.Helper()
	key, err := defaultEmailUnsubscribeSigningKey()
	if err != nil {
		t.Fatalf("the test environment holds no JWT signing key: %s", err)
	}
	token, err := signEmailUnsubscribeToken(key, stream, networkId, userAuth)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// A sender pointed at a stand-in SES endpoint that signs links with the
// deployment's keys and checks streams in the database, as production does.
func emailUnsubscribeDbTestSender(t testing.TB) (*AWSMessageSender, *awsEndpointFixture) {
	t.Helper()
	endpoint := newAwsEndpoint(t, "text/xml", accountEmailSenderTestSendRawEmailResponse)
	return endpoint.sender(5 * time.Second), endpoint
}

func emailUnsubscribeDbTestEarnings() *EpochEarningsTemplate {
	return &EpochEarningsTemplate{Epoch: 9, Points: 12.5, ShareBps: 10, Rank: 3, Total: 40, EpochEnd: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)}
}

// The epoch earnings link: a forged link and one for another address change
// nothing; the link POSTed records the opt-out for its address alone, leaves
// product updates on, and a repeat is fine. The sender then sends the earnings
// email to every address but that one.
func TestEmailUnsubscribePostStopsEpochEarningsForItsRecipient(t *testing.T) {
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Setenv("WARP_DOMAIN", emailUnsubscribeTestDomain)
		networkId, userAuth := emailUnsubscribeDbTestNetwork(t, "unsubscribe-earnings")
		otherNetworkId, otherUserAuth := emailUnsubscribeDbTestNetwork(t, "unsubscribe-earnings-other")
		stream := string(EmailUnsubscribeStreamEpochEarnings)
		now := server.NowUtc()

		token := emailUnsubscribeDbTestToken(t, EmailUnsubscribeStreamEpochEarnings, networkId, userAuth)
		raw, _ := base64.RawURLEncoding.DecodeString(token)
		raw[len(raw)-1] ^= 0x01
		forged := base64.RawURLEncoding.EncodeToString(raw)
		forOtherAddress := emailUnsubscribeDbTestToken(t, EmailUnsubscribeStreamEpochEarnings, networkId, otherUserAuth)
		for _, refused := range []string{forged, forOtherAddress} {
			if response := emailUnsubscribePost(ctx, refused, defaultEmailUnsubscribeVerifyKey, now); response.StatusCode != 400 {
				t.Fatalf("a refused link answered %d, want 400", response.StatusCode)
			}
		}
		if model.HasEmailUnsubscribe(ctx, userAuth, stream) || model.HasEmailUnsubscribe(ctx, otherUserAuth, stream) {
			t.Fatal("a refused link recorded an unsubscribe")
		}

		if response := EmailUnsubscribePost(ctx, token); response.StatusCode != 200 {
			t.Fatalf("the link answered %d: %s", response.StatusCode, response.Html)
		}
		if !model.HasEmailUnsubscribe(ctx, userAuth, stream) {
			t.Fatal("the unsubscribe was not recorded")
		}
		if model.HasEmailUnsubscribe(ctx, otherUserAuth, stream) {
			t.Fatal("another address was unsubscribed")
		}
		if mail := model.GetNetworkMailState(ctx, networkId); !mail.ProductUpdates {
			t.Fatal("unsubscribing from the earnings email turned product updates off")
		}
		if response := EmailUnsubscribePost(ctx, token); response.StatusCode != 200 {
			t.Fatalf("a repeated unsubscribe answered %d", response.StatusCode)
		}

		sender, endpoint := emailUnsubscribeDbTestSender(t)
		if err := sender.SendAccountMessageTemplate(userAuth, emailUnsubscribeDbTestEarnings(), AccountEmailNetwork(networkId)); err != nil {
			t.Fatalf("send to the unsubscribed address: %v", err)
		}
		if count := endpoint.requestCount.Load(); count != 0 {
			t.Fatalf("the earnings email went to the unsubscribed address (%d SES calls)", count)
		}
		if err := sender.SendAccountMessageTemplate(otherUserAuth, emailUnsubscribeDbTestEarnings(), AccountEmailNetwork(otherNetworkId)); err != nil {
			t.Fatalf("send to the other address: %v", err)
		}
		if count := endpoint.requestCount.Load(); count != 1 {
			t.Fatalf("the earnings email to the other address made %d SES calls, want 1", count)
		}
		message := accountEmailTestReadRaw(t, accountEmailTestCall(t, endpoint))
		if message.header.Get("List-Unsubscribe-Post") != "List-Unsubscribe=One-Click" {
			t.Fatal("the earnings email went without one-click unsubscribe")
		}
	})
}

// The product updates link (the gift-ending offer's) turns product updates
// off for its recipient, as Brevo's unsubscribe does, and the sender then
// keeps the offer back. A link for the earnings stream does not touch product
// updates, and a link for another address changes nothing.
func TestEmailUnsubscribePostTurnsProductUpdatesOff(t *testing.T) {
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Setenv("WARP_DOMAIN", emailUnsubscribeTestDomain)
		networkId, userAuth := emailUnsubscribeDbTestNetwork(t, "unsubscribe-updates")
		_, otherUserAuth := emailUnsubscribeDbTestNetwork(t, "unsubscribe-updates-other")
		now := server.NowUtc()

		forOtherAddress := emailUnsubscribeDbTestToken(t, EmailUnsubscribeStreamProductUpdates, networkId, otherUserAuth)
		if response := emailUnsubscribePost(ctx, forOtherAddress, defaultEmailUnsubscribeVerifyKey, now); response.StatusCode != 400 {
			t.Fatalf("a link for another address answered %d, want 400", response.StatusCode)
		}
		earnings := emailUnsubscribeDbTestToken(t, EmailUnsubscribeStreamEpochEarnings, networkId, userAuth)
		if response := emailUnsubscribePost(ctx, earnings, defaultEmailUnsubscribeVerifyKey, now); response.StatusCode != 200 {
			t.Fatalf("the earnings link answered %d", response.StatusCode)
		}
		if mail := model.GetNetworkMailState(ctx, networkId); !mail.ProductUpdates {
			t.Fatal("a link for another stream turned product updates off")
		}

		gift := &GiftEndingTemplate{EndTime: now.Add(14 * 24 * time.Hour), Lang: "en"}
		sender, endpoint := emailUnsubscribeDbTestSender(t)
		if err := sender.SendAccountMessageTemplate(userAuth, gift, AccountEmailNetwork(networkId)); err != nil {
			t.Fatalf("send before the unsubscribe: %v", err)
		}
		if count := endpoint.requestCount.Load(); count != 1 {
			t.Fatalf("the offer before the unsubscribe made %d SES calls, want 1", count)
		}

		token := emailUnsubscribeDbTestToken(t, EmailUnsubscribeStreamProductUpdates, networkId, userAuth)
		if response := EmailUnsubscribePost(ctx, token); response.StatusCode != 200 {
			t.Fatalf("the link answered %d: %s", response.StatusCode, response.Html)
		}
		mail := model.GetNetworkMailState(ctx, networkId)
		if mail.ProductUpdates || mail.Source != "unsubscribe" {
			t.Fatalf("product updates %v with source %q, want off by an unsubscribe", mail.ProductUpdates, mail.Source)
		}
		if err := sender.SendAccountMessageTemplate(userAuth, gift, AccountEmailNetwork(networkId)); err != nil {
			t.Fatalf("send after the unsubscribe: %v", err)
		}
		if count := endpoint.requestCount.Load(); count != 1 {
			t.Fatalf("the offer went after the unsubscribe (%d SES calls)", count)
		}
	})
}
