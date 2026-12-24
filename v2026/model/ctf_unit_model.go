package model

// Capture the flag's units and distinct addresses (sn CAPTURETHEFLAG.md §4.2,
// WHITEPAPER.md §8.4, §8.6.2), from the verify index (verify_model.go,
// verify_head_model.go).
//
// A provider's unit is the egress prefix the verify head model pins for it in
// the epoch: the keyed /29 of its IPv4 address first, else the /48 of its IPv6
// address, under the egress hash key, exactly the hash a confirmed hop of that
// window records. An extender's unit is the same hash of its active IPv4
// address, else its active IPv6 address. Two candidates of a role are
// distinct when they share no keyed IPv4 address and no keyed IPv6 /64: the
// exact-address identities of the verify index, never a raw address.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// The verify head model's window of a settlement epoch, which pins hold a
// provider's prefix for (verifyHeadHashWindow).
func CtfVerifyHeadWindow(epoch uint64) string {
	return fmt.Sprintf("e%d", epoch)
}

// A miner's unit, its family and its keyed addresses.
type CtfEgress struct {
	// nil when the miner has no unit
	Unit *[32]byte
	// 4 or 6, 0 when unknown
	UnitFamily int
	// the unit is the verify head model's pin of the epoch; otherwise it is
	// the prefix of the miner's live address
	Pinned bool
	// the keyed IPv4 addresses and IPv6 /64s it holds, ascending
	Addresses [][32]byte
}

// GetCtfProviderEgress reads each provider's unit for an epoch and the keyed
// addresses it holds now. The unit is the prefix pinned in the epoch's window
// (a trail's pin, else the SN Top board's); with pin, a provider that has
// neither gets the board's pin of its live candidate, as the board pins it.
// The family is that of the live address whose prefix the pin is, else unknown.
//
// A provider the verify model cannot pin, because no family of its attributes
// to it alone (providers behind one IPv4 address, as a household NAT or a
// mobile CGNAT puts them), has no pin. Its unit is then the stored prefix
// hash of its live IPv4 address, else of its IPv6 address, unpinned: the same
// keyed /29 or /48, so the duplicate rule, not the bijection, picks one of the
// providers sharing an address. The reads are pipelined 512 providers at a
// time.
//
// From the per-epoch keys on (verify_egress_epoch_key_model.go) a unit and the
// family of a pin are read from the epoch window's own index, under its key,
// as every pin of the epoch is; a window whose key is gone gives no unpinned
// unit. The keyed addresses, which the census compares between providers
// only, are read where attribution reads now (verifyEgressSpaces), so every
// provider's are under one key.
func GetCtfProviderEgress(ctx context.Context, clientIds []server.Id, settings *VerifySettings, epoch uint64, pin bool) map[server.Id]*CtfEgress {
	egresses := map[server.Id]*CtfEgress{}
	if len(clientIds) == 0 {
		return egresses
	}
	window := CtfVerifyHeadWindow(epoch)
	pins := getVerifyHeadPrefixPins(ctx, clientIds, settings, window, pin)
	windowSettings, windowKeyed := VerifyEgressSettingsForWindow(ctx, settings, window, pin)
	readSpace := verifyEgressSpacesNow(ctx, settings).read
	nowMs := uint64(server.NowUtc().UnixMilli())
	server.Redis(ctx, func(r server.RedisClient) {
		for start := 0; start < len(clientIds); start += 512 {
			chunk := clientIds[start:min(start+512, len(clientIds))]
			cmds := make([][]*redis.MapStringStringCmd, len(chunk))
			_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
				for i, clientId := range chunk {
					for _, reverseKey := range verifyClientEgressKeys(clientId) {
						cmds[i] = append(cmds[i], pipe.HGetAll(ctx, reverseKey))
					}
				}
				return nil
			})
			if err != nil && !errors.Is(err, redis.Nil) {
				server.Raise(err)
			}
			for i, clientId := range chunk {
				versions := []map[string]string{}
				for _, cmd := range cmds[i] {
					fields, _ := cmd.Result()
					live, _ := splitVerifyEgressFields(fields, nowMs)
					versions = append(versions, live)
				}
				egress := ctfEgressOfLive(newVerifyLiveEgress(verifySpaceEgressFields(readSpace, versions), versions[1]))
				windowLive := verifyLiveEgress{byFamily: map[int][]verifyLiveEgressAddress{}}
				if windowKeyed {
					windowLive = newVerifyLiveEgress(verifySpaceEgressFields(windowSettings, versions), versions[1])
				}
				if pinned, ok := pins[clientId]; ok {
					unit := pinned
					egress.Unit = &unit
					egress.UnitFamily = ctfPinFamily(windowLive, pinned)
					egress.Pinned = true
				} else if unit, family, ok := ctfLiveUnit(windowLive); ok {
					egress.Unit = &unit
					egress.UnitFamily = family
				}
				egresses[clientId] = egress
			}
		}
	})
	return egresses
}

// The keyed addresses of a provider's live egress: each IPv4 address and each
// IPv6 /64, in either family, ascending.
func ctfEgressOfLive(live verifyLiveEgress) *CtfEgress {
	egress := &CtfEgress{}
	seen := map[string]bool{}
	for _, family := range []int{4, 6} {
		for _, network := range live.networks(family) {
			if seen[network] {
				continue
			}
			seen[network] = true
			if decoded, err := hex.DecodeString(network); err == nil && len(decoded) == 32 {
				egress.Addresses = append(egress.Addresses, [32]byte(decoded))
			}
		}
	}
	slices.SortFunc(egress.Addresses, func(a, b [32]byte) int { return slices.Compare(a[:], b[:]) })
	return egress
}

// The least stored prefix hash of the first family, IPv4 then IPv6, with a
// live address, whether or not the family attributes to the client.
func ctfLiveUnit(live verifyLiveEgress) ([32]byte, int, bool) {
	for _, family := range []int{4, 6} {
		scores := []string{}
		for _, address := range live.byFamily[family] {
			if address.score != "" {
				scores = append(scores, address.score)
			}
		}
		if 0 < len(scores) {
			if decoded, err := hex.DecodeString(slices.Min(scores)); err == nil && len(decoded) == 32 {
				return [32]byte(decoded), family, true
			}
		}
	}
	return [32]byte{}, 0, false
}

// The family of the live address whose stored prefix hash is the pin, IPv4
// first, or 0 when no live address has it.
func ctfPinFamily(live verifyLiveEgress, pinned [32]byte) int {
	pinnedHex := hex.EncodeToString(pinned[:])
	for _, family := range []int{4, 6} {
		for _, address := range live.byFamily[family] {
			if address.score == pinnedHex {
				return family
			}
		}
	}
	return 0
}

// CtfExtenderEgress is an extender's unit and keyed addresses from its active
// addresses (§8.6.2): the prefix of its IPv4 address, else of its IPv6
// address, and the keyed IPv4 address and IPv6 /64 it holds.
func CtfExtenderEgress(ipv4 *netip.Addr, ipv6 *netip.Addr, settings *VerifySettings) *CtfEgress {
	egress := &CtfEgress{}
	for _, ip := range []*netip.Addr{ipv4, ipv6} {
		if ip == nil || !ip.IsValid() {
			continue
		}
		address := ip.Unmap()
		if egress.Unit == nil {
			unit := VerifyEgressIpHashWithSettings(address, settings)
			egress.Unit = &unit
			egress.UnitFamily = 4
			if address.Is6() {
				egress.UnitFamily = 6
			}
		}
		egress.Addresses = append(egress.Addresses, verifyEgressNetworkHash(address, settings))
	}
	slices.SortFunc(egress.Addresses, func(a, b [32]byte) int { return slices.Compare(a[:], b[:]) })
	return egress
}
