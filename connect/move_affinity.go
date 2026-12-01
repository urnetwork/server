package connect

// Affinity moves: placing a client next to the destinations it sends to.
//
// A resident's forward reaches its destination's resident in process when both
// residents are in this process (resident_local_forward.go), over a socket on
// this host when they are on the same host, and over a socket across the LAN
// otherwise. Measured on 2026-12-01, about 95% of forward bytes went over
// sockets, about as random placement over the fleet's processes would send
// them: placement ignored destinations, and most forward bytes crossed the LAN.
//
// A window client sends nearly all its payload to one provider. The forwards
// count the payload they deliver to sockets and the host they reached
// (ResidentForward.socketByteCount, socketHost), and each mover tick reads what
// they delivered since the last (Resident.moveCandidate). A client whose
// socket payload went mostly to one other host is an affinity candidate, and
// on a host that the balance leaves alone (not evacuating, not in emergency,
// not above the band) the mover sends it an advisory move to that host, the
// most bytes first. The client opens its new transport there, and the arrival
// takes the resident over (MOVE.md §5.3): its forwards to that host's residents
// no longer cross the LAN.
//
// A move names a host, not a process (D4): the host's lb splits clients over
// its processes by their source address (LBALT.md §4.3), so the arrival lands
// in its destination's process, where delivery is in memory, only when the
// split puts it there, and otherwise in another process of the same host,
// which skips the switch.
//
// What keeps it safe:
//   - Only capable clients on direct carriers, with no open streams and no move
//     outstanding, as for arrival moves; and never a client that arrived by a
//     move (D9), so a moved client stays put.
//   - Providers are never moved: the clients they serve move to them.
//   - A client of several hosts stays: the affinity host must take
//     MoveAffinityMinShare of its socket payload, and at least
//     MoveAffinityMinByteCount since the last tick, so each move pays for its
//     reconnect.
//   - The target must be within the band and below MoveTargetMaxCpu, and each
//     move this tick takes one resident of its room, so affinity never makes a
//     host a balance source by itself. A host above the band runs its balance
//     moves instead, which move only idle residents (D7), not the active
//     clients that affinity places.
//   - Every move shares the fleet, source and target budget, the six hour
//     cooldown, the DB guard, the target breaker and the control's mode with
//     balance moves. Dry run counts them as would-send with trigger affinity.
//   - Advisory moves are make-before-break: the client builds the new transport
//     first, keeps the old one on failure, declines under the D11 rules, and
//     Transfer resends what was not acknowledged (MOVE.md §5.2).

import (
	"net/netip"
	"slices"
	"strings"
)

// Why a resident is not an affinity candidate, beyond the arrival tests.
const (
	// a transport declared provide intent
	moveIneligibleProvider = "provider"
	// its forwards delivered no socket payload to another host
	moveIneligibleNoAffinity = "no_affinity"
	// below MoveAffinityMinByteCount
	moveIneligibleAffinitySmall = "affinity_small"
	// below MoveAffinityMinShare of its socket payload
	moveIneligibleAffinitySplit = "affinity_split"
)

// Whether the resident is an affinity candidate: the arrival tests (capable,
// direct carriers, no streams, not arrived by a move, no move outstanding), no
// provide intent, and an affinity host that took at least
// MoveAffinityMinByteCount and MoveAffinityMinShare of its socket payload.
// Empty for a candidate, else the first reason it is not.
func affinityMoveIneligibility(candidate *MoveCandidate, settings *ExchangeMoverSettings) string {
	if reason := arrivalMoveIneligibility(candidate); reason != moveEligible {
		return reason
	}
	if candidate.ProvideIntent {
		return moveIneligibleProvider
	}
	if candidate.AffinityHost == "" || candidate.AffinityByteCount == 0 {
		return moveIneligibleNoAffinity
	}
	if candidate.AffinityByteCount < settings.MoveAffinityMinByteCount {
		return moveIneligibleAffinitySmall
	}
	if float64(candidate.AffinityByteCount) < settings.MoveAffinityMinShare*float64(candidate.SocketByteCount) {
		return moveIneligibleAffinitySplit
	}
	return moveEligible
}

// Up to count affinity candidates in the order to try: the most bytes to the
// affinity host first, then by client id.
func affinityMoveOrder(candidates []*MoveCandidate, settings *ExchangeMoverSettings, count int) []*MoveCandidate {
	eligible := []*MoveCandidate{}
	for _, candidate := range candidates {
		if affinityMoveIneligibility(candidate, settings) == moveEligible {
			eligible = append(eligible, candidate)
		}
	}
	slices.SortStableFunc(eligible, func(a *MoveCandidate, b *MoveCandidate) int {
		if a.AffinityByteCount != b.AffinityByteCount {
			if b.AffinityByteCount < a.AffinityByteCount {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ClientId.String(), b.ClientId.String())
	})
	return eligible[:min(max(0, count), len(eligible))]
}

// The hosts an affinity move may target, sorted by host: those moveTargets
// allows, except that the load must be below the band's upper edge rather than
// the mean, and the deficit is the room left below that edge. A host inside
// the band takes affinity moves until it reaches the edge, and no further.
func affinityMoveTargets(
	fleet *moveFleetLoad,
	ownHost string,
	tolerance float64,
	targetMaxCpu float64,
	inventory map[string]MoveInventoryHost,
	breakerOpen func(netip.Addr) bool,
) []*moveTarget {
	if !fleet.hasMean() {
		return nil
	}
	return moveTargetsBelow(fleet, fleet.bandEdge(tolerance), ownHost, targetMaxCpu, inventory, breakerOpen)
}

// The target among targets for a client of families whose affinity host is
// host: that host's, while it has room and an address in one of the families.
// Nil otherwise.
func affinityMoveTarget(targets []*moveTarget, host string, families moveFamilies) *moveTarget {
	for _, target := range targets {
		if target.host == host {
			if 0 < target.deficit && target.offers(families) {
				return target
			}
			return nil
		}
	}
	return nil
}
