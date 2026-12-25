package controller

// Unsubscribes against the local test database: a network that one address
// signs in to in several ways counts once, for Brevo's report and for our own
// link, and Brevo's report takes the address off the lists.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// A network with product updates on whose admin signs in to it with one
// address in every given way beside the password.
func unsubscribeTestNetwork(t testing.TB, ctx context.Context, label string, ssoAuthTypes ...string) (networkId server.Id, userId server.Id, userAuth string) {
	t.Helper()
	networkId, userId = server.NewId(), server.NewId()
	userAuth = model.Testing_CreateNetwork(ctx, networkId, label+"-"+networkId.String(), userId)
	server.Tx(ctx, func(tx server.PgTx) {
		for _, authType := range ssoAuthTypes {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_user_auth_sso (user_id, auth_type, user_auth, auth_jwt)
					VALUES ($1, $2, $3, '')
				`,
				userId,
				authType,
				userAuth,
			))
		}
	})
	setUnsubscribeTestCreateTime(ctx, networkId, server.NowUtc().AddDate(0, -2, 0))
	model.AccountPreferencesSetForNetwork(ctx, networkId, true)
	model.SetNetworkProductUpdatesSource(ctx, networkId, onboarding.ConsentSourceSettings, server.NowUtc().AddDate(0, -2, 0))
	return
}

func setUnsubscribeTestCreateTime(ctx context.Context, networkId server.Id, createTime time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET create_time = $2 WHERE network_id = $1`, networkId, createTime))
	})
}

// Posts Brevo's report as the api does, and returns a raise as an error.
func postUnsubscribeTestReport(ctx context.Context, email string) (returnErr error) {
	defer func() {
		if r := recover(); r != nil {
			returnErr = fmt.Errorf("%v", r)
		}
	}()
	clientSession := session.NewLocalClientSession(ctx, "", nil)
	defer clientSession.Cancel()
	clientSession.Header = map[string][]string{"Authorization": {brevoWebhookTestAuthorization}}
	_, returnErr = BrevoWebhook(&BrevoWebhookArgs{Event: "unsubscribed", Email: email}, clientSession)
	return
}

func requireUnsubscribed(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	mail := model.GetNetworkMailState(ctx, networkId)
	if mail.ProductUpdates || mail.Source != onboarding.ConsentSourceUnsubscribe {
		t.Fatalf("product updates after the unsubscribe: on %t, source %q", mail.ProductUpdates, mail.Source)
	}
}

// Brevo reports an unsubscribe with the address alone. The network of an admin
// with a password and a provider, or with two providers, counts once, and other
// networks are left alone.
func TestBrevoUnsubscribeOfAnAddressWithSeveralSignIns(t *testing.T) {
	pushBrevoWebhookTestUsers(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		otherNetworkId, _, _ := unsubscribeTestNetwork(t, ctx, "unsubscribe-other", "google")
		for _, ssoAuthTypes := range [][]string{{}, {"google"}, {"google", "apple"}} {
			networkId, _, userAuth := unsubscribeTestNetwork(t, ctx, "unsubscribe-sign-ins", ssoAuthTypes...)
			if err := postUnsubscribeTestReport(ctx, userAuth); err != nil {
				t.Fatalf("a password and %v: the report failed: %v", ssoAuthTypes, err)
			}
			requireUnsubscribed(t, ctx, networkId)
		}
		if !model.GetNetworkMailState(ctx, otherNetworkId).ProductUpdates {
			t.Fatal("another address was unsubscribed")
		}
	})
}

// Brevo's report finds the network whatever the letter case of its address.
func TestBrevoUnsubscribeOfAnAddressInAnotherLetterCase(t *testing.T) {
	pushBrevoWebhookTestUsers(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, _, userAuth := unsubscribeTestNetwork(t, ctx, "unsubscribe-letter-case")
		if err := postUnsubscribeTestReport(ctx, " "+strings.ToUpper(userAuth)); err != nil {
			t.Fatal(err)
		}
		requireUnsubscribed(t, ctx, networkId)
	})
}

// Our own unsubscribe link counts the network once too.
func TestEmailUnsubscribePostOfAnAddressWithSeveralSignIns(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, _, userAuth := unsubscribeTestNetwork(t, ctx, "unsubscribe-link", "google", "apple")
		token := emailUnsubscribeDbTestToken(t, EmailUnsubscribeStreamProductUpdates, networkId, userAuth)
		if response := EmailUnsubscribePost(ctx, token); response.StatusCode != 200 {
			t.Fatalf("the link answered %d", response.StatusCode)
		}
		requireUnsubscribed(t, ctx, networkId)
	})
}

// The address leaves Brevo's lists too: the report queues the sync of its
// network's admin, which finds product updates off.
func TestBrevoUnsubscribeQueuesTheListsSync(t *testing.T) {
	pushBrevoWebhookTestUsers(t)
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, otherUserId, _ := unsubscribeTestNetwork(t, ctx, "unsubscribe-lists-other")
		_, userId, userAuth := unsubscribeTestNetwork(t, ctx, "unsubscribe-lists")
		if err := postUnsubscribeTestReport(ctx, userAuth); err != nil {
			t.Fatal(err)
		}
		requireQueuedMirror(t, ctx, userId)
		if on, _, _, _ := model.GetProductUpdateUserEmailsForUser(ctx, userId); on {
			t.Fatal("the queued sync finds product updates on")
		}
		if pendingProductUpdatesSyncs(ctx)[task.RunOnce("sync_product_updates_for_user", otherUserId).String()] != nil {
			t.Fatal("the report queued another network's sync")
		}
	})
}
