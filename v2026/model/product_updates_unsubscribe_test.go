package model

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/onboarding"
)

// An unsubscribe turns off only what was on before it: a later switch-on and a
// newer network stay, and what nothing dates is not decided.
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
		{"on, and the time still an unsubscribe's", &ProductUpdatesOnNetwork{CreateTime: old, HasPreference: true, Source: onboarding.ConsentSourceUnsubscribe, SourceTime: at(0)}, unsubscribeTime, ProductUpdatesUnsubscribeUnclear},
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
}
