package model

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The retirement of an identity that a newer identity of its own network
// displaced from its tcp address (connect/EXTENDER.md C2, C3).
//
// One tcp address -- an ip and the port it is dialed on -- serves one
// identity: the extender's listener presents a leaf signed by its own key, and
// a probe or a client checks the leaf against the record's key (B3). So an
// activation accepted on the tcp carrier proves that no other key answers at
// its address. An identity of the same network still listed there can no
// longer pass a probe or carry a client on it. Before this, the probes failed
// it ("extender leaf is not signed by the record key") until its failure
// budget ran out and revoked it, about an hour on, gossip carried it all the
// while, and the probes for its return kept failing it for days. A provider
// that restarts without its state makes a new identity at its address every
// time, so these piled up.
//
// The activation that proves the address retires them at once instead, through
// the probes' own path: each displaced address is deactivated, and an identity
// left with no active address is revoked, its revocation signed and queued in
// the same transaction (revokeNetworkExtenderInTx). Only what the proof covers
// is retired:
//   - identities of the activating network. Another network's identity at a
//     shared address is never touched; the probes judge it on their own.
//   - identities created before the activating one. An older identity that
//     takes the address back retires no newer one, so two identities can never
//     retire each other in turn; the probes judge the newer one.
//   - addresses probed over tcp on the same family, ip and port. An address
//     accepted on the webrtc carrier alone is reached through its own client,
//     so several of one network's legitimately share an ip behind a nat, and so
//     do tcp addresses on other ports.
//   - the displaced address alone. An identity keeps its address on the other
//     family, which the activation proved nothing about.
//
// A retired address is left with no failures, so the probes for an address's
// return, which take back only what the probes removed
// (GetNetworkExtenderRecoveryProbeTargets), leave it alone: its identity comes
// back only by activating again where it is reachable.

// Testing_NetworkExtenderRetireBarrier, when set, runs inside the retirement's
// transaction after the displaced addresses are deactivated and before the
// identities' other addresses are read, as Testing_NetworkExtenderProbeBarrier
// does in a probe's. Test only, and never set in production.
var Testing_NetworkExtenderRetireBarrier func()

// One address an activation retired.
type NetworkExtenderRetirement struct {
	ExtenderId server.Id
	IpVersion  int
	// the identity lost its last active address with this one and was revoked
	ExtenderRevoked bool
}

// Retires the identities that the activation's address on ipVersion displaced
// (see the file header). `activated` is what ActivateNetworkExtender stored; an
// activation whose address on the family does not list the tcp carrier proved
// no tcp address and retires nothing. retireTime is when the addresses are
// retired and the revocations issued, raised past the newest record of each
// identity revoked so the revocation wins over it in every directory (B5).
func RetireDisplacedNetworkExtenders(
	ctx context.Context,
	activated *NetworkExtenderWithAddresses,
	ipVersion int,
	retireTime time.Time,
	signRevocation NetworkExtenderRevocationSigner,
) []*NetworkExtenderRetirement {
	var address *NetworkExtenderAddress
	for _, activatedAddress := range activated.Addresses {
		if activatedAddress.IpVersion == ipVersion {
			address = activatedAddress
		}
	}
	if address == nil || !slices.Contains(address.Carriers, connect.ExtenderCarrierTcp) {
		return []*NetworkExtenderRetirement{}
	}

	var retirements []*NetworkExtenderRetirement
	server.Tx(ctx, func(tx server.PgTx) {
		retirements = []*NetworkExtenderRetirement{}

		// the displaced extenders first, in extender id order, then their
		// addresses: the order every writer of more than one row of an
		// extender takes them in (lockNetworkExtenderInTx). Taking the
		// addresses first, this held a displaced identity's address while it
		// waited for that identity's other address, which a probe failing the
		// other family holds while it waits for this one. An address is probed
		// over tcp when it lists tcp, or lists no webrtc (probeExtenderAddress)
		extenderIds := []server.Id{}
		result, err := tx.Query(
			ctx,
			`
			SELECT network_extender.extender_id
			FROM network_extender
			JOIN network_extender_address ON
				network_extender_address.extender_id = network_extender.extender_id
			WHERE
				network_extender.network_id = $1 AND
				network_extender.extender_id != $2 AND
				network_extender.create_time < $3 AND
				network_extender.active AND
				network_extender_address.active AND
				network_extender_address.ip_version = $4 AND
				network_extender_address.ip = $5 AND
				COALESCE(network_extender_address.tcp_port, network_extender.tcp_port) = $6 AND
				(
					network_extender_address.carriers ~ $7 OR
					network_extender_address.carriers !~ $8
				)
			ORDER BY network_extender.extender_id
			FOR UPDATE OF network_extender
			`,
			activated.Extender.NetworkId,
			activated.Extender.ExtenderId,
			activated.Extender.CreateTime.UTC(),
			ipVersion,
			address.Ip,
			address.DialTcpPort(activated.Extender),
			extenderTcpCarriersPattern,
			extenderWebRtcCarriersPattern,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var extenderId server.Id
				server.Raise(result.Scan(&extenderId))
				extenderIds = append(extenderIds, extenderId)
			}
		})
		if len(extenderIds) == 0 {
			return
		}

		// An extender holds one address per family, so each id is one address.
		// The rows the selection matched cannot change under the extenders'
		// locks: only an activation, which upserts the extender first, moves
		// an address or its carriers.
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender_address
			SET
				active = false,
				consecutive_probe_failures = 0
			WHERE
				extender_id = ANY($1::uuid[]) AND
				ip_version = $2 AND
				active
			`,
			extenderIds,
			ipVersion,
		))

		if Testing_NetworkExtenderRetireBarrier != nil {
			Testing_NetworkExtenderRetireBarrier()
		}

		for _, extenderId := range extenderIds {
			retirement := &NetworkExtenderRetirement{
				ExtenderId: extenderId,
				IpVersion:  ipVersion,
			}
			retirements = append(retirements, retirement)
			if 0 < len(getActiveNetworkExtenderAddressesInTx(ctx, tx, extenderId)) {
				continue
			}
			extender := getNetworkExtenderInTx(ctx, tx, extenderId)
			if extender == nil || !extender.Active {
				continue
			}
			revokeTime := retireTime
			if extender.RecordIssueTime != nil {
				// a revocation at or before the newest record loses to it (B5),
				// whatever the clocks of the hosts that issued them say
				if recordAfter := extender.RecordIssueTime.Add(time.Millisecond); revokeTime.Before(recordAfter) {
					revokeTime = recordAfter
				}
			}
			revokeNetworkExtenderInTx(ctx, tx, extender, revokeTime, signRevocation)
			retirement.ExtenderRevoked = true
		}
	})
	return retirements
}
