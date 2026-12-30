package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/onboarding"
)

// An unsubscribe turns off what was on before it, and what nothing dates. A
// later switch-on and a newer network stay, a switch-on whose own time was not
// kept too when it came after this unsubscribe was recorded.
func TestProductUpdatesOnNetworkUnsubscribe(t *testing.T) {
	unsubscribeTime := productUpdatesSourceTimeStart.AddDate(0, 0, 14)
	at := func(d time.Duration) *time.Time {
		t := unsubscribeTime.Add(d)
		return &t
	}
	old := unsubscribeTime.AddDate(-1, 0, 0)
	for _, test := range []struct {
		name            string
		network         *ProductUpdatesOnNetwork
		unsubscribeTime time.Time
		want            ProductUpdatesUnsubscribeVerdict
	}{
		{"on before", &ProductUpdatesOnNetwork{CreateTime: old, HasPreference: true, SourceTime: at(-time.Second)}, unsubscribeTime, ProductUpdatesUnsubscribeApplies},
		{"on again after", &ProductUpdatesOnNetwork{CreateTime: old, HasPreference: true, SourceTime: at(time.Second)}, unsubscribeTime, ProductUpdatesUnsubscribeTurnedOnAgain},
		{"on, and the time still this unsubscribe's", &ProductUpdatesOnNetwork{CreateTime: old, HasPreference: true, Source: onboarding.ConsentSourceUnsubscribe, SourceTime: at(0)}, unsubscribeTime, ProductUpdatesUnsubscribeTurnedOnAgain},
		{"on, and the time still an unsubscribe's record after it", &ProductUpdatesOnNetwork{CreateTime: old, HasPreference: true, Source: onboarding.ConsentSourceUnsubscribe, SourceTime: at(time.Second)}, unsubscribeTime, ProductUpdatesUnsubscribeTurnedOnAgain},
		{"on, and the time still an older unsubscribe's", &ProductUpdatesOnNetwork{CreateTime: old, HasPreference: true, Source: onboarding.ConsentSourceUnsubscribe, SourceTime: at(-time.Second)}, unsubscribeTime, ProductUpdatesUnsubscribeUnclear},
		{"on, and an unsubscribe without a time", &ProductUpdatesOnNetwork{CreateTime: old, HasPreference: true, Source: onboarding.ConsentSourceUnsubscribe}, unsubscribeTime, ProductUpdatesUnsubscribeUnclear},
		{"on by default", &ProductUpdatesOnNetwork{CreateTime: old}, unsubscribeTime, ProductUpdatesUnsubscribeApplies},
		{"made after", &ProductUpdatesOnNetwork{CreateTime: *at(time.Second)}, unsubscribeTime, ProductUpdatesUnsubscribeNewerNetwork},
		{"made after, with a preference", &ProductUpdatesOnNetwork{CreateTime: *at(time.Second), HasPreference: true, SourceTime: at(time.Second)}, unsubscribeTime, ProductUpdatesUnsubscribeNewerNetwork},
		{"no time, unchanged since times are kept", &ProductUpdatesOnNetwork{CreateTime: old, HasPreference: true}, unsubscribeTime, ProductUpdatesUnsubscribeApplies},
		{"no time, unsubscribed before times are kept", &ProductUpdatesOnNetwork{CreateTime: old, HasPreference: true}, productUpdatesSourceTimeStart.Add(-time.Second), ProductUpdatesUnsubscribeUnclear},
	} {
		if verdict := test.network.Unsubscribe(test.unsubscribeTime); verdict != test.want {
			t.Errorf("%s: %s, want %s", test.name, verdict, test.want)
		}
	}
	for verdict, want := range map[ProductUpdatesUnsubscribeVerdict]bool{
		ProductUpdatesUnsubscribeApplies:       true,
		ProductUpdatesUnsubscribeUnclear:       true,
		ProductUpdatesUnsubscribeTurnedOnAgain: false,
		ProductUpdatesUnsubscribeNewerNetwork:  false,
	} {
		if verdict.TurnsOff() != want {
			t.Errorf("%s turns off: %t, want %t", verdict, !want, want)
		}
	}
}

// A choice made between the read and the write stands, and leaves no record:
// another time, or a preference where there was none.
func TestUnsubscribeProductUpdatesOnNetworkKeepsAChoiceMadeMeanwhile(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		email := Testing_CreateNetwork(ctx, networkId, "unsubscribe-meanwhile", userId)
		now := server.NowUtc().Truncate(time.Second)
		clear := func() {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM account_preferences WHERE network_id = $1`, networkId))
			})
		}
		read := func() *ProductUpdatesOnNetwork {
			t.Helper()
			networks := ListProductUpdatesOnNetworksForEmail(ctx, email)
			if len(networks) != 1 || networks[0].NetworkId != networkId {
				t.Fatalf("%d networks for the address", len(networks))
			}
			return networks[0]
		}
		requireStands := func(network *ProductUpdatesOnNetwork) {
			t.Helper()
			changed := false
			server.Tx(ctx, func(tx server.PgTx) {
				changed = UnsubscribeProductUpdatesOnNetworkInTx(tx, ctx, network, now)
			})
			if changed || !GetNetworkMailState(ctx, networkId).ProductUpdates || HasOnboardingEvent(ctx, networkId, EventProductUpdatesUnsubscribeApplied) {
				t.Fatal("a choice made meanwhile was taken back")
			}
		}

		clear()
		byDefault := read()
		// the tick's first write, before its source's
		AccountPreferencesSetForNetwork(ctx, networkId, true)
		requireStands(byDefault)

		SetNetworkProductUpdatesSource(ctx, networkId, onboarding.ConsentSourceSettings, now.Add(-time.Hour))
		chosen := read()
		SetNetworkProductUpdatesSource(ctx, networkId, onboarding.ConsentSourceSettings, now.Add(time.Hour))
		requireStands(chosen)
	})
}
