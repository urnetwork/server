package controller

// A person's product updates choice against the local test database: it is
// saved whole or not at all, and nothing but another choice changes it.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/onboarding"
	"github.com/urnetwork/server/v2026/session"
)

// Refuses the given statement on account_preferences (a trigger's event)
// while f runs, and returns what f raised.
func refusePreferencesStatement(ctx context.Context, event string, f func()) (refusal error) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			CREATE FUNCTION synthetic_preferences_refuse() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'synthetic preferences refusal'; END $$
		`))
		server.RaisePgResult(tx.Exec(ctx, fmt.Sprintf(`
			CREATE TRIGGER synthetic_preferences_refuse BEFORE %s ON account_preferences
			FOR EACH ROW EXECUTE FUNCTION synthetic_preferences_refuse()
		`, event)))
	})
	defer server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DROP TRIGGER synthetic_preferences_refuse ON account_preferences`))
		server.RaisePgResult(tx.Exec(ctx, `DROP FUNCTION synthetic_preferences_refuse()`))
	})
	defer func() {
		if r := recover(); r != nil {
			refusal = fmt.Errorf("%v", r)
		}
	}()
	f()
	return
}

// A settings change that ends before its time is saved changes nothing: a tick
// with an earlier choice's time would read as older than an unsubscribe made
// between the two.
func TestProductUpdatesSettingSavesWithItsTime(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId, userAuth := unsubscribeTestNetwork(t, ctx, "settings-whole")
		clientSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "settings-whole", false, false))
		defer clientSession.Cancel()
		offTime := server.NowUtc().AddDate(0, 0, -2).Truncate(time.Second)
		unsubscribeTime := offTime.Add(24 * time.Hour)
		model.AccountPreferencesSetForNetwork(ctx, networkId, false)
		model.SetNetworkProductUpdatesSource(ctx, networkId, onboarding.ConsentSourceSettings, offTime)

		turnOn := func() {
			if _, err := AccountPreferencesSetBySettings(&model.AccountPreferencesSetArgs{ProductUpdates: true}, clientSession); err != nil {
				t.Fatal(err)
			}
		}
		if refusal := refusePreferencesStatement(ctx, "UPDATE OF product_updates_source_time", turnOn); refusal == nil {
			t.Fatal("the change did not save its time")
		}
		for _, on := range model.ListProductUpdatesOnNetworksForEmail(ctx, userAuth) {
			t.Errorf("an ended change left the tick on, and an unsubscribe before it reads as %s", on.Unsubscribe(unsubscribeTime))
		}
		mail := model.GetNetworkMailState(ctx, networkId)
		if mail.ProductUpdates || mail.Source != onboarding.ConsentSourceSettings || mail.SourceTime == nil || !mail.SourceTime.Equal(offTime) {
			t.Fatalf("an ended change left on %t, source %q, time %v", mail.ProductUpdates, mail.Source, mail.SourceTime)
		}
		if len(pendingProductUpdatesSyncs(ctx)) != 0 {
			t.Fatal("an ended change queued a sync")
		}

		turnOn()
		networks := model.ListProductUpdatesOnNetworksForEmail(ctx, userAuth)
		if len(networks) != 1 || networks[0].Unsubscribe(unsubscribeTime) != model.ProductUpdatesUnsubscribeTurnedOnAgain {
			t.Fatalf("%d networks after the change, or an unsubscribe before it applies", len(networks))
		}
		if len(pendingProductUpdatesSyncs(ctx)) != 1 {
			t.Fatal("the change queued no sync")
		}
	})
}

// A verification queues the lists' sync and writes only a missing preference,
// so it changes no choice made while it runs.
func TestAuthVerifyKeepsTheProductUpdatesSetting(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId, _ := unsubscribeTestNetwork(t, ctx, "verify-keeps")
		clientSession := session.Testing_CreateClientSession(ctx, session.NewByJwt(networkId, userId, "verify-keeps", false, false))
		defer clientSession.Cancel()
		before := model.GetNetworkMailState(ctx, networkId)

		verify := func() { defaultAuthVerifyEffects().syncProductUpdates(clientSession) }
		if refusal := refusePreferencesStatement(ctx, "UPDATE", verify); refusal != nil {
			t.Fatalf("a verification wrote the setting: %v", refusal)
		}
		after := model.GetNetworkMailState(ctx, networkId)
		if after.ProductUpdates != before.ProductUpdates || after.Source != before.Source || !after.SourceTime.Equal(*before.SourceTime) {
			t.Fatalf("a verification changed %+v to %+v", before, after)
		}
		if len(pendingProductUpdatesSyncs(ctx)) != 1 {
			t.Fatal("a verification queued no sync")
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM account_preferences WHERE network_id = $1`, networkId))
		})
		verify()
		if preferences := model.AccountPreferencesGet(clientSession); preferences == nil || !preferences.ProductUpdates {
			t.Fatalf("a verification left a network without a preference at %+v", preferences)
		}
	})
}
