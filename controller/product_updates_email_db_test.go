package controller

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/onboarding"
	"github.com/urnetwork/server/session"
)

// The product-updates email against the database: the consent is recorded
// with its evidence, the address is mailable only after its confirmation
// link, the limits hold, and turning the tick off, an unsubscribe and the
// network's removal end it.

// productUpdatesEmailCapturingSender keeps the confirmation emails instead of
// sending them.
type productUpdatesEmailCapturingSender struct {
	stateLock sync.Mutex
	sends     []productUpdatesEmailCapturedSend
}

type productUpdatesEmailCapturedSend struct {
	to       string
	template *ProductUpdatesConfirmTemplate
}

func (self *productUpdatesEmailCapturingSender) SendAccountMessageTemplate(userAuth string, template Template, sendOpts ...any) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if confirm, ok := template.(*ProductUpdatesConfirmTemplate); ok {
		self.sends = append(self.sends, productUpdatesEmailCapturedSend{to: userAuth, template: confirm})
	}
	return nil
}

func (self *productUpdatesEmailCapturingSender) last(t testing.TB) productUpdatesEmailCapturedSend {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.sends) == 0 {
		t.Fatal("no confirmation email was sent")
	}
	return self.sends[len(self.sends)-1]
}

func (self *productUpdatesEmailCapturingSender) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.sends)
}

// testingProductUpdatesEmailToken is the token in a confirmation email's link.
func testingProductUpdatesEmailToken(t testing.TB, send productUpdatesEmailCapturedSend) string {
	link, err := url.Parse(send.template.ConfirmUrl)
	if err != nil {
		t.Fatal(err)
	}
	if link.Scheme != "https" || link.Host != "ur.io" || link.Path != "/email/confirm" {
		t.Fatalf("link %s", send.template.ConfirmUrl)
	}
	return link.Query().Get("t")
}

// testingOpenNetworkWithoutEmailLogin is a network whose admin signs in with
// no email (as a seed phrase or a wallet does), and its session.
func testingOpenNetworkWithoutEmailLogin(t testing.TB, ctx context.Context, name string) (server.Id, *session.ClientSession) {
	networkId := server.NewId()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, userId)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET user_auth = NULL WHERE user_id = $1`, userId))
	})
	if model.NetworkHasEmailLogin(ctx, networkId) {
		t.Fatal("the fixture network still has an email login")
	}
	return networkId, session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})
}

func testingProductUpdatesConsentArgs(email string, surface string) *model.AccountPreferencesSetArgs {
	return &model.AccountPreferencesSetArgs{
		ProductUpdates:      true,
		ProductUpdatesEmail: email,
		Consent: &model.ProductUpdatesConsent{
			TextVersion: "product_updates_email_1",
			Platform:    "android",
			AppVersion:  "2026.11.30-1",
			Locale:      "de-DE",
			Surface:     surface,
		},
	}
}

// testingLapsedCandidate reports whether the lapsed re-engagement scan finds
// the network: its one connect.day two days before now.
func testingLapsedCandidate(t testing.TB, ctx context.Context, networkId server.Id, connectDay time.Time) bool {
	for _, candidate := range model.ListLapsedReengagementCandidates(ctx, connectDay.Add(-time.Hour), connectDay.Add(time.Hour), 100000) {
		if candidate.NetworkId == networkId {
			return true
		}
	}
	return false
}

func TestProductUpdatesEmailConsentRecordedAndMailableOnlyAfterConfirmation(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		sender := &productUpdatesEmailCapturingSender{}
		previousSender := GetAWSMessageSender()
		SetMessageSender(sender)
		defer SetMessageSender(previousSender)
		settings := DefaultProductUpdatesEmailSettings()

		networkId, clientSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-email")
		connectDay := server.NowUtc().Add(-48 * time.Hour)
		if err := model.AddOnboardingEvent(ctx, &model.OnboardingEvent{
			EventId: server.NewId(), NetworkId: networkId, Name: model.EventConnectDay,
			At: connectDay, ReceivedAt: connectDay, Platform: "android", Props: map[string]any{},
		}); err != nil {
			t.Fatal(err)
		}

		// before: the row shows the email field, no address, the tick off
		before, err := AccountPreferencesGet(clientSession)
		if err != nil || before.ProductUpdatesEmail == nil || before.ProductUpdatesEmail.EmailLogin || before.ProductUpdatesEmail.Email != "" {
			t.Fatalf("before %+v %v", before, err)
		}
		if testingLapsedCandidate(t, ctx, networkId, connectDay) {
			t.Fatal("a network with no address is a campaign candidate")
		}

		// the tick on with an address: the consent and its evidence
		result, err := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs(" Reader@EXAMPLE.com ", "prompt"), clientSession)
		if err != nil || result.Error != nil {
			t.Fatalf("set %+v %v", result, err)
		}
		state := result.Preferences.ProductUpdatesEmail
		if !result.Preferences.ProductUpdates || state.Email != "Reader@example.com" || state.Confirmed {
			t.Fatalf("after the consent %+v %+v", result.Preferences, state)
		}
		row := model.GetLatestProductUpdatesEmail(ctx, networkId)
		if row == nil || !row.Live() || row.ConfirmTime != nil {
			t.Fatalf("row %+v", row)
		}
		if row.ConsentTextVersion != "product_updates_email_1" || row.ConsentPlatform != "android" ||
			row.ConsentAppVersion != "2026.11.30-1" || row.ConsentLocale != "de-DE" || row.ConsentSurface != "prompt" ||
			row.ConsentTime.IsZero() {
			t.Fatalf("evidence %+v", row)
		}
		mail := model.GetNetworkMailState(ctx, networkId)
		if !mail.ProductUpdates || mail.Source != onboarding.ConsentSourceOptIn {
			t.Fatalf("mail state %+v", mail)
		}

		// not mailable before the confirmation: no address for the engine,
		// and the scan's filter leaves the network out
		if address, ok := model.GetNetworkMailAddress(ctx, networkId); ok {
			t.Fatalf("mailable before the confirmation: %s", address)
		}
		if testingLapsedCandidate(t, ctx, networkId, connectDay) {
			t.Fatal("an unconfirmed address is a campaign candidate")
		}

		// the confirmation email, in the consent's language, with a link
		sendResult, err := sendProductUpdatesEmailConfirmation(ctx, row.ConsentId, settings, sender, server.NowUtc())
		if err != nil || sendResult.Outcome != "sent" {
			t.Fatalf("send %+v %v", sendResult, err)
		}
		send := sender.last(t)
		if send.to != "Reader@example.com" || send.template.Language() != "de" || send.template.ValidDays != 14 {
			t.Fatalf("sent %+v", send)
		}
		token := testingProductUpdatesEmailToken(t, send)
		if after, _ := AccountPreferencesGet(clientSession); after.ProductUpdatesEmail.ConfirmSentAt == "" {
			t.Fatalf("the send time is not shown: %+v", after.ProductUpdatesEmail)
		}

		// a wrong token confirms nothing
		if confirm, _ := ProductUpdatesEmailConfirm(&ProductUpdatesEmailConfirmArgs{Token: token + "x"}, clientSession); confirm.Status != model.ProductUpdatesEmailConfirmInvalid {
			t.Fatalf("wrong token %+v", confirm)
		}
		if _, ok := model.GetNetworkMailAddress(ctx, networkId); ok {
			t.Fatal("a wrong token confirmed")
		}

		// the link confirms, and a second click reads the same
		for i := 0; i < 2; i += 1 {
			confirm, err := ProductUpdatesEmailConfirm(&ProductUpdatesEmailConfirmArgs{Token: token}, clientSession)
			if err != nil || confirm.Status != model.ProductUpdatesEmailConfirmConfirmed {
				t.Fatalf("confirm %d %+v %v", i, confirm, err)
			}
		}
		address, ok := model.GetNetworkMailAddress(ctx, networkId)
		if !ok || address != "Reader@example.com" {
			t.Fatalf("mail address %q %t", address, ok)
		}
		if !testingLapsedCandidate(t, ctx, networkId, connectDay) {
			t.Fatal("a confirmed address is not a campaign candidate")
		}
		if after, _ := AccountPreferencesGet(clientSession); !after.ProductUpdatesEmail.Confirmed || after.ProductUpdatesEmail.ConfirmSentAt != "" {
			t.Fatalf("after the confirmation %+v", after.ProductUpdatesEmail)
		}
		// nothing more is sent to a confirmed address
		if again, _ := sendProductUpdatesEmailConfirmation(ctx, row.ConsentId, settings, sender, server.NowUtc()); again.Outcome != "confirmed" {
			t.Fatalf("a confirmed consent sent again: %+v", again)
		}

		// the tick off ends the address: not mailable, not shown
		off, err := AccountPreferencesSetBySettings(&model.AccountPreferencesSetArgs{ProductUpdates: false}, clientSession)
		if err != nil || off.Preferences.ProductUpdates || off.Preferences.ProductUpdatesEmail.Email != "" {
			t.Fatalf("off %+v %v", off, err)
		}
		if _, ok := model.GetNetworkMailAddress(ctx, networkId); ok {
			t.Fatal("mailable after the tick turned off")
		}
		if ended := model.GetLatestProductUpdatesEmail(ctx, networkId); ended.Live() || ended.EndReason != model.ProductUpdatesEmailEndSettings {
			t.Fatalf("ended %+v", ended)
		}
		if testingLapsedCandidate(t, ctx, networkId, connectDay) {
			t.Fatal("a network that turned the tick off is a campaign candidate")
		}
		// the link of an ended consent confirms nothing
		if confirm, _ := ProductUpdatesEmailConfirm(&ProductUpdatesEmailConfirmArgs{Token: token}, clientSession); confirm.Status != model.ProductUpdatesEmailConfirmExpired {
			t.Fatalf("ended link %+v", confirm)
		}
	})
}

// A new address replaces the one waiting, whose link stops working; the
// emails are limited per network and per address; an old link expires.
func TestProductUpdatesEmailConfirmationLimits(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		sender := &productUpdatesEmailCapturingSender{}
		previousSender := GetAWSMessageSender()
		SetMessageSender(sender)
		defer SetMessageSender(previousSender)
		settings := DefaultProductUpdatesEmailSettings()
		now := server.NowUtc()

		networkId, clientSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-limits")
		address := "limits-" + strings.ReplaceAll(networkId.String(), "-", "") + "@example.com"

		if _, err := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs(address, "settings"), clientSession); err != nil {
			t.Fatal(err)
		}
		first := model.GetLatestProductUpdatesEmail(ctx, networkId)
		if result, _ := sendProductUpdatesEmailConfirmation(ctx, first.ConsentId, settings, sender, now); result.Outcome != "sent" {
			t.Fatalf("first send %+v", result)
		}
		firstToken := testingProductUpdatesEmailToken(t, sender.last(t))

		// within the minute: refused
		if result, _ := sendProductUpdatesEmailConfirmation(ctx, first.ConsentId, settings, sender, now.Add(10*time.Second)); result.Outcome != "rate_limited" {
			t.Fatalf("a send within the minute %+v", result)
		}
		// a resend after it: a new link, and the old one stops working
		if result, _ := sendProductUpdatesEmailConfirmation(ctx, first.ConsentId, settings, sender, now.Add(2*time.Minute)); result.Outcome != "sent" {
			t.Fatalf("resend %+v", result)
		}
		secondToken := testingProductUpdatesEmailToken(t, sender.last(t))
		if confirm, _ := ProductUpdatesEmailConfirm(&ProductUpdatesEmailConfirmArgs{Token: firstToken}, clientSession); confirm.Status != model.ProductUpdatesEmailConfirmInvalid {
			t.Fatalf("a replaced link %+v", confirm)
		}
		if result, _ := sendProductUpdatesEmailConfirmation(ctx, first.ConsentId, settings, sender, now.Add(4*time.Minute)); result.Outcome != "sent" {
			t.Fatalf("third send %+v", result)
		}
		// three in the day: the fourth is refused, and the set says so
		if result, _ := sendProductUpdatesEmailConfirmation(ctx, first.ConsentId, settings, sender, now.Add(6*time.Minute)); result.Outcome != "rate_limited" {
			t.Fatalf("fourth send %+v", result)
		}
		if result, _ := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs(address, "settings"), clientSession); result.Error == nil || result.Error.Code != productUpdatesEmailErrorRateLimited {
			t.Fatalf("a resend over the limit %+v", result)
		}
		if sender.count() != 3 {
			t.Fatalf("%d emails, want 3", sender.count())
		}

		// another network can't mail the same address more within the day
		otherId, otherSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-limits-other")
		if result, _ := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs(strings.ToUpper(address), "settings"), otherSession); result.Error == nil || result.Error.Code != productUpdatesEmailErrorRateLimited {
			t.Fatalf("the address's limit across networks %+v", result)
		}
		if other := model.GetLatestProductUpdatesEmail(ctx, otherId); other == nil || !other.Live() || other.ConfirmSentTime != nil {
			t.Fatalf("the refused consent still holds, unsent: %+v", other)
		}

		// a link older than its validity expires
		thirdToken := testingProductUpdatesEmailToken(t, sender.last(t))
		status, _ := model.ConfirmProductUpdatesEmail(ctx, productUpdatesConfirmTokenHash(thirdToken), settings.ConfirmValidity, now.Add(settings.ConfirmValidity+time.Hour))
		if status != model.ProductUpdatesEmailConfirmExpired {
			t.Fatalf("an old link %s", status)
		}
		if secondToken == thirdToken {
			t.Fatal("a resend reused its link")
		}

		// a new address replaces the one waiting: the old consent ends, and
		// its link confirms nothing. The network's three emails of the day are
		// spent, so the new consent holds unsent until a later try.
		replacement := "replacement-" + strings.ReplaceAll(networkId.String(), "-", "") + "@example.com"
		result, err := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs(replacement, "settings"), clientSession)
		if err != nil || result.Error == nil || result.Error.Code != productUpdatesEmailErrorRateLimited || result.Preferences.ProductUpdatesEmail.Email != replacement {
			t.Fatalf("replace %+v %+v %v", result, result.Error, err)
		}
		if latest := model.GetLatestProductUpdatesEmail(ctx, networkId); latest.Email != replacement || !latest.Live() || latest.ConfirmSentTime != nil {
			t.Fatalf("the replacement %+v", latest)
		}
		if ended := model.GetProductUpdatesEmail(ctx, first.ConsentId); ended.Live() || ended.EndReason != model.ProductUpdatesEmailEndReplaced {
			t.Fatalf("replaced %+v", ended)
		}
		if confirm, _ := ProductUpdatesEmailConfirm(&ProductUpdatesEmailConfirmArgs{Token: thirdToken}, clientSession); confirm.Status != model.ProductUpdatesEmailConfirmExpired {
			t.Fatalf("a replaced consent's link %+v", confirm)
		}
	})
}

// An unsubscribe (Brevo's webhook) ends the address and turns the product
// updates off with the unsubscribe as their source; the network's removal
// deletes the records.
func TestProductUpdatesEmailUnsubscribeAndRemoval(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		sender := &productUpdatesEmailCapturingSender{}
		previousSender := GetAWSMessageSender()
		SetMessageSender(sender)
		defer SetMessageSender(previousSender)
		settings := DefaultProductUpdatesEmailSettings()

		networkId, clientSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-unsubscribe")
		address := "unsub-" + strings.ReplaceAll(networkId.String(), "-", "") + "@example.com"
		if _, err := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs(address, "settings"), clientSession); err != nil {
			t.Fatal(err)
		}
		row := model.GetLatestProductUpdatesEmail(ctx, networkId)
		if result, _ := sendProductUpdatesEmailConfirmation(ctx, row.ConsentId, settings, sender, server.NowUtc()); result.Outcome != "sent" {
			t.Fatalf("send %+v", result)
		}
		if confirm, _ := ProductUpdatesEmailConfirm(&ProductUpdatesEmailConfirmArgs{Token: testingProductUpdatesEmailToken(t, sender.last(t))}, clientSession); confirm.Status != model.ProductUpdatesEmailConfirmConfirmed {
			t.Fatalf("confirm %+v", confirm)
		}

		ended := model.UnsubscribeProductUpdatesEmailForEmail(ctx, strings.ToUpper(address), server.NowUtc())
		if len(ended) != 1 || ended[0].NetworkId != networkId {
			t.Fatalf("unsubscribe ended %+v", ended)
		}
		if _, ok := model.GetNetworkMailAddress(ctx, networkId); ok {
			t.Fatal("mailable after the unsubscribe")
		}
		mail := model.GetNetworkMailState(ctx, networkId)
		if mail.ProductUpdates || mail.Source != onboarding.ConsentSourceUnsubscribe {
			t.Fatalf("mail state %+v", mail)
		}
		if latest := model.GetLatestProductUpdatesEmail(ctx, networkId); latest.EndReason != model.ProductUpdatesEmailEndUnsubscribe {
			t.Fatalf("end %+v", latest)
		}

		var emails []string
		server.Tx(ctx, func(tx server.PgTx) {
			emails = model.DeleteProductUpdatesEmailsInTx(tx, ctx, networkId)
		})
		if len(emails) != 1 || emails[0] != address {
			t.Fatalf("removal %+v", emails)
		}
		if model.GetLatestProductUpdatesEmail(ctx, networkId) != nil {
			t.Fatal("the records outlive the network")
		}
	})
}

// A network that signs in with an email keeps the plain tick: an address is
// refused, and none is recorded.
func TestProductUpdatesEmailRefusedWithAnEmailLogin(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId := server.NewId()
		userId := server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "synthetic-product-updates-login", userId)
		clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId})

		result, err := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs("other@example.com", "settings"), clientSession)
		if err != nil || result.Error == nil || result.Error.Code != productUpdatesEmailErrorEmailLogin {
			t.Fatalf("set %+v %v", result, err)
		}
		if !result.Preferences.ProductUpdates || !result.Preferences.ProductUpdatesEmail.EmailLogin || result.Preferences.ProductUpdatesEmail.Email != "" {
			t.Fatalf("preferences %+v", result.Preferences)
		}
		if model.GetLatestProductUpdatesEmail(ctx, networkId) != nil {
			t.Fatal("an address was recorded for an email login")
		}
		if address, ok := model.GetNetworkMailAddress(ctx, networkId); !ok || !strings.HasSuffix(address, "@bringyour.com") {
			t.Fatalf("the login is the address: %q %t", address, ok)
		}
	})
}
