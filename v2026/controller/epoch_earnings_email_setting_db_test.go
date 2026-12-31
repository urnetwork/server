package controller

// The account Settings switch for the epoch earnings email against the local
// test database. After the email's one-click link stopped the earnings email,
// turning the switch on makes the next one go out again, and turning it off
// stops it, through the same opt-out the send checks. Before the switch the
// only way back was support deleting the opt-out by hand. The SES calls go to
// a local stand-in endpoint.

import (
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The root cause: an address that stopped the earnings email with its
// one-click link had no way back in. The link's opt-out keeps the next
// earnings email from going; the switch turned on through
// EpochEarningsEmailSet sends it again, with its unsubscribe link, and turned
// off it stops it once more. Another address's opt-out is never touched.
func TestEpochEarningsEmailOnSendsTheNextEarningsEmailAgain(t *testing.T) {
	withAccountEmailSenderTestConfig(t, &EmailConfig{CompanySenderEmail: accountEmailSenderTestConfigSender})
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		t.Setenv("WARP_DOMAIN", emailUnsubscribeTestDomain)
		networkId, userAuth := emailUnsubscribeDbTestNetwork(t, "earnings-setting")
		_, otherUserAuth := emailUnsubscribeDbTestNetwork(t, "earnings-setting-other")
		stream := string(EmailUnsubscribeStreamEpochEarnings)
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId})

		// the other address stopped the earnings email too, and stays stopped
		model.AddEmailUnsubscribe(ctx, otherUserAuth, stream, server.NowUtc())

		token := emailUnsubscribeDbTestToken(t, EmailUnsubscribeStreamEpochEarnings, networkId, userAuth)
		if response := EmailUnsubscribePost(ctx, token); response.StatusCode != 200 {
			t.Fatalf("the link answered %d: %s", response.StatusCode, response.Html)
		}
		sender, endpoint := emailUnsubscribeDbTestSender(t)
		if err := sender.SendAccountMessageTemplate(userAuth, emailUnsubscribeDbTestEarnings(), AccountEmailNetwork(networkId)); err != nil {
			t.Fatalf("send after the unsubscribe: %v", err)
		}
		if count := endpoint.requestCount.Load(); count != 0 {
			t.Fatalf("the earnings email went after the unsubscribe (%d SES calls)", count)
		}
		setting, err := EpochEarningsEmailGet(clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if *setting != (EpochEarningsEmailResult{EmailLogin: true, EpochEarningsEmail: false}) {
			t.Fatalf("the setting after the unsubscribe = %+v, want the email login with the earnings email off", setting)
		}

		on, err := EpochEarningsEmailSet(&EpochEarningsEmailSetArgs{EpochEarningsEmail: true}, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if on.Error != nil || !on.EmailLogin || !on.EpochEarningsEmail {
			t.Fatalf("turning the earnings email on = %+v", on)
		}
		if model.HasEmailUnsubscribe(ctx, userAuth, stream) {
			t.Fatal("the opt-out the send checks is still recorded")
		}
		if err := sender.SendAccountMessageTemplate(userAuth, emailUnsubscribeDbTestEarnings(), AccountEmailNetwork(networkId)); err != nil {
			t.Fatalf("send after turning the earnings email on: %v", err)
		}
		if count := endpoint.requestCount.Load(); count != 1 {
			t.Fatalf("the earnings email after turning it on made %d SES calls, want 1", count)
		}
		message := accountEmailTestReadRaw(t, accountEmailTestCall(t, endpoint))
		if message.header.Get("List-Unsubscribe-Post") != "List-Unsubscribe=One-Click" {
			t.Fatal("the earnings email went without one-click unsubscribe")
		}
		if setting, err := EpochEarningsEmailGet(clientSession); err != nil || !setting.EpochEarningsEmail {
			t.Fatalf("the setting after turning it on = %+v (%v)", setting, err)
		}
		// on again changes nothing
		if again, err := EpochEarningsEmailSet(&EpochEarningsEmailSetArgs{EpochEarningsEmail: true}, clientSession); err != nil || again.Error != nil || !again.EpochEarningsEmail {
			t.Fatalf("turning the earnings email on again = %+v (%v)", again, err)
		}

		off, err := EpochEarningsEmailSet(&EpochEarningsEmailSetArgs{EpochEarningsEmail: false}, clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if off.Error != nil || !off.EmailLogin || off.EpochEarningsEmail {
			t.Fatalf("turning the earnings email off = %+v", off)
		}
		if err := sender.SendAccountMessageTemplate(userAuth, emailUnsubscribeDbTestEarnings(), AccountEmailNetwork(networkId)); err != nil {
			t.Fatalf("send after turning the earnings email off: %v", err)
		}
		if count := endpoint.requestCount.Load(); count != 1 {
			t.Fatalf("the earnings email went after turning it off (%d SES calls)", count)
		}
		// off again changes nothing
		if again, err := EpochEarningsEmailSet(&EpochEarningsEmailSetArgs{EpochEarningsEmail: false}, clientSession); err != nil || again.Error != nil || again.EpochEarningsEmail {
			t.Fatalf("turning the earnings email off again = %+v (%v)", again, err)
		}

		if !model.HasEmailUnsubscribe(ctx, otherUserAuth, stream) {
			t.Fatal("the switch took back another address's opt-out")
		}
	})
}

// A network whose admin signs in with no email gets no earnings email: its
// setting reads as no email login, and a change is refused with
// no_email_login and records nothing.
func TestEpochEarningsEmailSetRefusesANetworkWithoutAnEmailLogin(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, clientSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-earnings-setting-no-email")

		setting, err := EpochEarningsEmailGet(clientSession)
		if err != nil {
			t.Fatal(err)
		}
		if *setting != (EpochEarningsEmailResult{}) {
			t.Fatalf("the setting of a network without an email login = %+v, want none", setting)
		}
		for _, on := range []bool{false, true} {
			result, err := EpochEarningsEmailSet(&EpochEarningsEmailSetArgs{EpochEarningsEmail: on}, clientSession)
			if err != nil {
				t.Fatal(err)
			}
			if result.Error == nil || result.Error.Code != epochEarningsEmailErrorNoEmailLogin || result.EmailLogin || result.EpochEarningsEmail {
				t.Fatalf("a change to %v without an email login = %+v, want refused with %s", on, result, epochEarningsEmailErrorNoEmailLogin)
			}
		}
	})
}
