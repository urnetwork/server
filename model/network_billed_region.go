package model

// Whether a network's payments came from outside the EEA and the UK (sidecar DESIGN-COMPUTE.md §4.3.1, §59.6): there a
// model may run on a machine whose holder isn't named, and inside it may not until counsel has answered. The network's
// own devices hold the rule; this says the one fact they cannot know, on GET /sidecar/limits.
//
// Kept are two times a network and never a country (owner decision 2026-12-10: rule outcomes only): when a payment last
// came from inside, and when one last came from outside (network_billed_region, MG2). Only a payment that moved money
// and names its country counts: the App Store's storefront, Play's region, and at Stripe the billing address and the
// card's issuer (controller/network_billed_region.go). An address a request comes from never does.
//
// The answer is yes only where a payment of the last networkBilledRegionAge came from outside and none from inside. A
// network that never paid, that paid in crypto, or that paid before this was kept is not known, which reads as inside.

import (
	"context"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// How long a payment says where its network is billed: a yearly plan's year and its grace.
const networkBilledRegionAge = 400 * 24 * time.Hour

// The countries that count as inside: the EU's, Iceland, Liechtenstein and Norway, the territories the EU's treaties
// hold in, the UK, and beside it Gibraltar, Guernsey, Jersey and the Isle of Man, whose cards and laws follow its own.
// EL and UK are the names some payment data give Greece and the UK.
var networkBilledInsideCountries = map[string]bool{
	"AT": true, "BE": true, "BG": true, "HR": true, "CY": true, "CZ": true, "DK": true, "EE": true, "FI": true,
	"FR": true, "DE": true, "GR": true, "HU": true, "IE": true, "IT": true, "LV": true, "LT": true, "LU": true,
	"MT": true, "NL": true, "PL": true, "PT": true, "RO": true, "SK": true, "SI": true, "ES": true, "SE": true,
	"IS": true, "LI": true, "NO": true,
	"AX": true, "GF": true, "GP": true, "MF": true, "MQ": true, "RE": true, "YT": true,
	"GB": true, "GI": true, "GG": true, "JE": true, "IM": true,
	"EL": true, "UK": true,
}

// Whether a payment that names countries came from inside, and whether it says: inside where any of them is, so an
// address and a card that disagree count as inside. A code that names no country says nothing.
func networkBilledInside(countries []string) (inside bool, known bool) {
	for _, country := range countries {
		code := NormalizeCountryCode(country)
		if networkBilledInsideCountries[code] {
			return true, true
		}
		known = known || IsCountryCode(code)
	}
	return false, known
}

// Keeps that a payment of the network, made at paidTime, came from countries. A payment told of again changes nothing,
// and neither does one for a network that is gone.
func SetNetworkBilledRegionInTx(tx server.PgTx, ctx context.Context, networkId server.Id, paidTime time.Time, countries ...string) {
	if !server.SidecarMg2Linked() {
		return
	}
	inside, known := networkBilledInside(countries)
	if !known {
		return
	}
	paidTime = paidTime.UTC()
	var insideTime, outsideTime *time.Time
	if inside {
		insideTime = &paidTime
	} else {
		outsideTime = &paidTime
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_billed_region (network_id, inside_time, outside_time)
			SELECT network_id, $2::timestamp, $3::timestamp
			FROM network
			WHERE network_id = $1
			FOR KEY SHARE
			ON CONFLICT (network_id) DO UPDATE
			SET
				inside_time = GREATEST(network_billed_region.inside_time, EXCLUDED.inside_time),
				outside_time = GREATEST(network_billed_region.outside_time, EXCLUDED.outside_time)
		`,
		networkId,
		insideTime,
		outsideTime,
	))
}

// The limits with where the network is billed, as GET /sidecar/limits answers them. A read that fails leaves it out,
// which holds the network to the rule for the inside.
func NetworkBilledLimits(ctx context.Context, networkId server.Id, limits *sidecar.QuotaLimits) *sidecar.QuotaLimits {
	outside := false
	if failure := server.HandleError(func() {
		outside = networkBilledOutside(ctx, networkId, server.NowUtc())
	}); failure != nil {
		glog.Warningf("[quota]%s: where it is billed did not read: %v\n", networkId, failure)
		return limits
	}
	if limits == nil || !outside {
		return limits
	}
	billed := *limits
	billed.BilledOutsideEeaUk = true
	return &billed
}

// Whether the network's payments say that it is billed outside at now. False where they do not say.
func networkBilledOutside(ctx context.Context, networkId server.Id, now time.Time) (outside bool) {
	if !server.SidecarMg2Linked() {
		return false
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					$2 < outside_time AND (inside_time IS NULL OR inside_time <= $2)
				FROM network_billed_region
				WHERE network_id = $1 AND outside_time IS NOT NULL
			`,
			networkId,
			now.UTC().Add(-networkBilledRegionAge),
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&outside))
			}
		})
	})
	return
}

// Removes the network's row in its deletion transaction, the one way a row goes.
func removeNetworkBilledRegionInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_billed_region WHERE network_id = $1`, networkId))
}
