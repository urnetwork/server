package controller

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/reengagement"
	"github.com/urnetwork/server/v2026/session"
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
// no email (as a seed phrase or a wallet does), and its session: no address on
// the user, and none among its sign-in methods, which the product-updates sync
// reads (network_user_auth_password, network_user_auth_sso).
func testingOpenNetworkWithoutEmailLogin(t testing.TB, ctx context.Context, name string) (server.Id, *session.ClientSession) {
	networkId := server.NewId()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, userId)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_user SET user_auth = NULL WHERE user_id = $1`, userId))
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user_auth_password WHERE user_id = $1`, userId))
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user_auth_sso WHERE user_id = $1`, userId))
	})
	if _, _, _, emails := model.GetProductUpdateUserEmailsForUser(ctx, userId); len(emails) != 0 {
		t.Fatalf("the fixture network still has email sign-ins: %v", emails)
	}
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

// The confirmation email respects suppression: no confirmation goes for a
// network whose marketing is suppressed, for an address a suppressed network
// mails (its login, or an address it gave for product updates), or for a
// consent from a country that gets no marketing. Each consent stays on file,
// unconfirmed, and never becomes mailable. A consent no suppression touches
// gets its email beside them, so the test fails if the check were skipped.
func TestProductUpdatesEmailConfirmationRespectsSuppression(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		sender := &productUpdatesEmailCapturingSender{}
		previousSender := GetAWSMessageSender()
		SetMessageSender(sender)
		defer SetMessageSender(previousSender)
		now := server.NowUtc()

		unique := func(label string, networkId server.Id) string {
			return label + "-" + strings.ReplaceAll(networkId.String(), "-", "") + "@example.com"
		}
		consent := func(clientSession *session.ClientSession, address string) *model.ProductUpdatesEmail {
			t.Helper()
			result, err := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs(address, "settings"), clientSession)
			if err != nil || result.Error != nil {
				t.Fatalf("consent %+v %v", result, err)
			}
			row := model.GetLatestProductUpdatesEmail(ctx, clientSession.ByJwt.NetworkId)
			if row == nil || !row.Live() {
				t.Fatalf("no live consent for %s", address)
			}
			return row
		}
		// the confirmation task, as the worker runs it
		worker := session.NewLocalClientSession(ctx, "", nil)
		defer worker.Cancel()
		send := func(row *model.ProductUpdatesEmail) string {
			t.Helper()
			result, err := SendProductUpdatesEmailConfirmation(
				&SendProductUpdatesEmailConfirmationArgs{ConsentId: row.ConsentId},
				worker,
			)
			if err != nil {
				t.Fatal(err)
			}
			return result.Outcome
		}
		requireSuppressed := func(label string, row *model.ProductUpdatesEmail) {
			t.Helper()
			sends := sender.count()
			if outcome := send(row); outcome != "suppressed" {
				t.Fatalf("%s: the confirmation's outcome is %q", label, outcome)
			}
			if sender.count() != sends {
				t.Fatalf("%s: a confirmation email went out", label)
			}
			after := model.GetProductUpdatesEmail(ctx, row.ConsentId)
			if !after.Live() || after.ConfirmSentTime != nil || after.ConfirmSendCount != 0 || after.ConfirmTime != nil {
				t.Fatalf("%s: the consent %+v", label, after)
			}
			if address, ok := model.GetNetworkMailAddress(ctx, row.NetworkId); ok {
				t.Fatalf("%s: mailable at %s", label, address)
			}
		}

		// a network suppressed after its consent (an operator's suppression):
		// neither the first email nor "Send the link again" goes
		suppressedId, suppressedSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-suppressed")
		suppressedRow := consent(suppressedSession, unique("suppressed", suppressedId))
		SuppressNetworkMarketing(ctx, suppressedId, reengagement.SuppressSanctions, now)
		requireSuppressed("a suppressed network", suppressedRow)
		requireSuppressed("a suppressed network's resend", consent(suppressedSession, suppressedRow.Email))

		// the login of a network that complained, given by another network
		loginId, loginUserId := server.NewId(), server.NewId()
		login := model.Testing_CreateNetwork(ctx, loginId, "synthetic-product-updates-complained", loginUserId)
		SuppressNetworkMarketing(ctx, loginId, reengagement.ExitComplained, now)
		_, loginAddressSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-login-address")
		requireSuppressed("a complained login", consent(loginAddressSession, strings.ToUpper(login)))

		// an address a network gave for product updates before it bounced,
		// given again by another network
		bouncedId, bouncedSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-bounced")
		bounced := unique("bounced", bouncedId)
		consent(bouncedSession, bounced)
		SuppressNetworkMarketing(ctx, bouncedId, reengagement.ExitBounced, now)
		_, bouncedAddressSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-bounced-address")
		requireSuppressed("a bounced network's address", consent(bouncedAddressSession, bounced))

		// a consent from a country that gets no marketing (the request's
		// address placed it in Iran): the consent kept the bit, never the
		// country
		countryId, countrySession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-country")
		countryRow := consent(countrySession, unique("country", countryId))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_product_updates_email SET consent_no_marketing = true WHERE consent_id = $1`, countryRow.ConsentId))
		})
		requireSuppressed("a no-marketing country", countryRow)
		// one the release before kept, with the country and no bit
		legacyId, legacySession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-legacy-country")
		legacyRow := consent(legacySession, unique("legacy-country", legacyId))
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_product_updates_email SET consent_no_marketing = NULL, consent_ip_country = 'IR' WHERE consent_id = $1`, legacyRow.ConsentId))
		})
		requireSuppressed("the release before's no-marketing country", legacyRow)

		// the control: a consent no suppression touches gets its email
		freeId, freeSession := testingOpenNetworkWithoutEmailLogin(t, ctx, "synthetic-product-updates-free")
		free := consent(freeSession, unique("free", freeId))
		if outcome := send(free); outcome != "sent" {
			t.Fatalf("the control's outcome is %q", outcome)
		}
		if sender.count() != 1 || sender.last(t).to != free.Email {
			t.Fatalf("%d emails, the last to %s", sender.count(), sender.last(t).to)
		}
	})
}

// The double opt-in reaches every campaign path: an address waits off Brevo's
// product-updates list, outside every scan and with no address for the
// engine until its link confirms it; only then does the sync list it, and a
// suppression takes it off again. The sync of a waiting address makes no
// Brevo call at all, so the test fails if the opt-in or the suppression were
// skipped.
func TestProductUpdatesEmailListedOnlyOnceConfirmed(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		sender := &productUpdatesEmailCapturingSender{}
		previousSender := GetAWSMessageSender()
		SetMessageSender(sender)
		defer SetMessageSender(previousSender)
		settings := DefaultProductUpdatesEmailSettings()

		networkId, clientSession := testingOpenNetworkWithoutEmailLogin(tb, ctx, "synthetic-product-updates-list")
		address := "list-" + strings.ReplaceAll(networkId.String(), "-", "") + "@example.com"
		// the consent: product updates on, the address waiting. It goes before
		// the Brevo fixture, which points the vault at an empty directory:
		// queuing the consent's tasks reads the vault's client.yml once
		if result, err := AccountPreferencesSetBySettings(testingProductUpdatesConsentArgs(address, "settings"), clientSession); err != nil || result.Error != nil {
			tb.Fatalf("consent %+v %v", result, err)
		}
		row := model.GetLatestProductUpdatesEmail(ctx, networkId)

		previousNetworks, previousUpdates := newNetworksListId, productUpdatesListId
		newNetworksListId, productUpdatesListId = func() int { return 101 }, func() int { return 102 }
		defer func() { newNetworksListId, productUpdatesListId = previousNetworks, previousUpdates }()
		brevo := newBrevoListFixture(t, address)
		owner := session.NewLocalClientSession(ctx, "", nil)
		defer owner.Cancel()
		sync := func(label string) {
			tb.Helper()
			if _, err := SyncProductUpdatesForUser(&SyncProductUpdatesForUserArgs{UserId: clientSession.ByJwt.UserId}, owner); err != nil {
				tb.Fatal(label, err)
			}
		}

		sync("waiting")
		if brevo.requests.Load() != 0 || brevo.on(102) {
			tb.Fatalf("a waiting address reached Brevo: %d requests, listed %t", brevo.requests.Load(), brevo.on(102))
		}
		for _, stream := range []string{reengagement.StreamLapsed, reengagement.StreamWinback, reengagement.StreamTrial} {
			if address, ok := reengagementMailAddress(ctx, networkId, stream); ok {
				tb.Fatalf("stream %s mails a waiting address: %s", stream, address)
			}
		}

		// the link confirms: listed, and the campaigns' address, except
		// stream T's, which mails email logins only
		if result, err := sendProductUpdatesEmailConfirmation(ctx, row.ConsentId, settings, sender, server.NowUtc()); err != nil || result.Outcome != "sent" {
			tb.Fatalf("send %+v %v", result, err)
		}
		if confirm, _ := ProductUpdatesEmailConfirm(&ProductUpdatesEmailConfirmArgs{Token: testingProductUpdatesEmailToken(tb, sender.last(tb))}, clientSession); confirm.Status != model.ProductUpdatesEmailConfirmConfirmed {
			tb.Fatalf("confirm %+v", confirm)
		}
		sync("confirmed")
		if !brevo.on(102) || brevo.on(101) {
			tb.Fatalf("the confirmed address's lists: network_users %t, new_networks %t", brevo.on(102), brevo.on(101))
		}
		for _, stream := range []string{reengagement.StreamLapsed, reengagement.StreamWinback} {
			if mailed, ok := reengagementMailAddress(ctx, networkId, stream); !ok || mailed != address {
				tb.Fatalf("stream %s does not mail the confirmed address: %q %t", stream, mailed, ok)
			}
		}
		if mailed, ok := reengagementMailAddress(ctx, networkId, reengagement.StreamTrial); ok {
			tb.Fatalf("stream T mails a product-updates address: %s", mailed)
		}

		// a suppression takes it off the list
		SuppressNetworkMarketing(ctx, networkId, reengagement.ExitComplained, server.NowUtc())
		sync("suppressed")
		if brevo.on(102) {
			tb.Fatal("a suppressed network's address stays on the list")
		}
	})
}
