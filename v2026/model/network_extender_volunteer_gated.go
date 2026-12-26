package model

import (
	"context"
	"net/netip"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The volunteer share of the gated tier (connect/EXTENDER.md R1; owner
// 2026-12-12, "Half gated, then more"): a share of the volunteers' new
// extenders is signed into the gated tier, so not every extender reaches the
// open channels by default. The share picks keys (controller
// ExtenderVolunteerGatedSelects), and the store decides here, in the
// activation's transaction, which of those it may gate:
//
//   - a key the store already holds keeps its tier. A key that was ever signed
//     open was queued for the mesh by that activation, so a published extender
//     stays open however the share grows, and a gated one stays gated while
//     the share selects it. A gated key the share no longer selects is signed
//     open at its next activation, which is what lowering the share means.
//   - a new key is gated only from a build that keeps a gated record off every
//     open channel, and only on an address no open record listed: an address
//     row of an open extender or of a canary, of any network, active or not,
//     is published already, and gating a new key there hides nothing. An IPv6
//     address counts with its /64, the prefix one host holds.
//
// The address rows keep each extender's latest address of each family, so an
// address an open extender held before it moved is no longer known here and
// reads as unpublished. Gating a new key there costs only reach, since a
// release hands it to few devices; it never publishes anything.

// Whether a volunteer activation the share selected is signed into the gated
// tier.
func volunteerGatedTierInTx(ctx context.Context, tx server.PgTx, activation *NetworkExtenderActivation) bool {
	var heldTier int
	held := false
	result, err := tx.Query(
		ctx,
		`SELECT directory_tier FROM network_extender WHERE public_key = $1`,
		activation.PublicKey,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&heldTier))
			held = true
		}
	})
	if held {
		return heldTier == connect.ExtenderDirectoryTierGated
	}
	if !activation.VolunteerGatedBuild {
		return false
	}
	return !networkExtenderAddressPublishedInTx(ctx, tx, activation.Ip)
}

// The prefix an address is judged published by: the address itself for IPv4,
// its /64 for IPv6. Invalid for an invalid address.
func networkExtenderPublishedPrefix(ip netip.Addr) netip.Prefix {
	ip = ip.Unmap().WithZone("")
	if ip.Is4() {
		return netip.PrefixFrom(ip, 32)
	}
	if ip.Is6() {
		prefix, err := ip.Prefix(64)
		if err == nil {
			return prefix
		}
	}
	return netip.Prefix{}
}

// Whether an open record listed an address within the prefix of `ip`: an
// address row of an open extender or of a canary, of any network, active or
// not. An address that cannot be read counts as published, which keeps its
// extender open.
func networkExtenderAddressPublishedInTx(ctx context.Context, tx server.PgTx, ip netip.Addr) bool {
	prefix := networkExtenderPublishedPrefix(ip)
	if !prefix.IsValid() {
		return true
	}
	published := false
	server.Raise(tx.QueryRow(
		ctx,
		`
		SELECT EXISTS (
			SELECT 1
			FROM network_extender_address
			INNER JOIN network_extender ON
				network_extender.extender_id = network_extender_address.extender_id
			WHERE
				network_extender_address.ip <<= $1::inet AND
				(
					network_extender.directory_tier = $2 OR
					network_extender.canary_channel IS NOT NULL
				)
		)
		`,
		prefix.String(),
		connect.ExtenderDirectoryTierOpen,
	).Scan(&published))
	return published
}
