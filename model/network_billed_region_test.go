//go:build sidecar_pending

package model

// Whether a network's payments came from outside the EEA and the UK (network_billed_region.go): yes only on a payment
// from outside with none from inside beside it, for as long as a payment counts, and for that network alone.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

func TestNetworkBilledInsideReadsEveryCountryAPaymentNames(t *testing.T) {
	for _, c := range []struct {
		name      string
		countries []string
		inside    bool
		known     bool
	}{
		{name: "none"},
		{name: "empty", countries: []string{"", " "}},
		{name: "no country's code", countries: []string{"ZZ", "EU", "A1", "USA"}},
		{name: "outside", countries: []string{"US"}, known: true},
		{name: "Switzerland is in neither", countries: []string{"CH"}, known: true},
		{name: "the EU", countries: []string{"de"}, inside: true, known: true},
		{name: "the EEA", countries: []string{"NO"}, inside: true, known: true},
		{name: "a territory of the EU's treaties", countries: []string{"RE"}, inside: true, known: true},
		{name: "the UK", countries: []string{"GB"}, inside: true, known: true},
		{name: "the UK by its other name", countries: []string{"UK"}, inside: true, known: true},
		{name: "Greece by its other name", countries: []string{"EL"}, inside: true, known: true},
		{name: "an address outside, a card from inside", countries: []string{"US", "FR"}, inside: true, known: true},
		{name: "an address inside, a card from outside", countries: []string{"FR", "US"}, inside: true, known: true},
		{name: "an address outside, a card that does not say", countries: []string{"US", ""}, known: true},
	} {
		inside, known := networkBilledInside(c.countries)
		if inside != c.inside || known != c.known {
			t.Errorf("%s: inside %t known %t, want %t %t", c.name, inside, known, c.inside, c.known)
		}
	}
	for country := range networkBilledInsideCountries {
		if country != "EL" && country != "UK" && !IsCountryCode(country) {
			t.Errorf("%s is no country's code", country)
		}
	}
}

func TestNetworkBilledOutsideOnlyOnPaymentsFromOutsideAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		day := 24 * time.Hour
		type payment struct {
			at        time.Time
			countries []string
		}
		networkIds := map[string]server.Id{}
		for _, c := range []struct {
			name     string
			payments []payment
			want     bool
		}{
			{name: "never paid"},
			{name: "paid from nowhere known", payments: []payment{{at: now, countries: []string{""}}}},
			{name: "outside", payments: []payment{{at: now, countries: []string{"US"}}}, want: true},
			{name: "inside", payments: []payment{{at: now, countries: []string{"DE"}}}},
			{name: "outside, then inside", payments: []payment{{at: now.Add(-30 * day), countries: []string{"US"}}, {at: now, countries: []string{"DE"}}}},
			{name: "inside, then outside", payments: []payment{{at: now.Add(-30 * day), countries: []string{"DE"}}, {at: now, countries: []string{"US"}}}},
			{name: "inside long ago, then outside", payments: []payment{{at: now.Add(-401 * day), countries: []string{"DE"}}, {at: now, countries: []string{"US"}}}, want: true},
			{name: "outside a year ago", payments: []payment{{at: now.Add(-365 * day), countries: []string{"US"}}}, want: true},
			{name: "outside long ago", payments: []payment{{at: now.Add(-401 * day), countries: []string{"US"}}}},
			// a store tells of an old payment again after a newer one
			{name: "an old payment told of last", payments: []payment{{at: now, countries: []string{"US"}}, {at: now.Add(-401 * day), countries: []string{"US"}}}, want: true},
		} {
			networkId := server.NewId()
			networkIds[c.name] = networkId
			Testing_CreateNetwork(ctx, networkId, "billed-"+networkId.String(), server.NewId())
			for _, payment := range c.payments {
				server.Tx(ctx, func(tx server.PgTx) {
					SetNetworkBilledRegionInTx(tx, ctx, networkId, payment.at, payment.countries...)
				})
			}
			if outside := networkBilledOutside(ctx, networkId, server.NowUtc()); outside != c.want {
				t.Errorf("%s: outside is %t, want %t", c.name, outside, c.want)
			}
		}

		// the limits carry a yes, never on the caller's own, and leave a no out
		limits := &sidecar.QuotaLimits{Tier: "pro"}
		billed := NetworkBilledLimits(ctx, networkIds["outside"], limits)
		connect.AssertEqual(t, billed.BilledOutsideEeaUk, true)
		connect.AssertEqual(t, billed.Tier, "pro")
		connect.AssertEqual(t, limits.BilledOutsideEeaUk, false)
		connect.AssertEqual(t, NetworkBilledLimits(ctx, networkIds["inside"], limits).BilledOutsideEeaUk, false)

		// a network that is gone keeps no row, and gets none
		server.Tx(ctx, func(tx server.PgTx) {
			removeNetworkBilledRegionInTx(ctx, tx, networkIds["outside"])
			SetNetworkBilledRegionInTx(tx, ctx, server.NewId(), now, "US")
		})
		connect.AssertEqual(t, networkBilledOutside(ctx, networkIds["outside"], now), false)
		rows := 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT count(*) FROM network_billed_region
				WHERE NOT EXISTS (SELECT 1 FROM network WHERE network.network_id = network_billed_region.network_id)
			`).Scan(&rows))
		})
		connect.AssertEqual(t, rows, 0)
	})
}
