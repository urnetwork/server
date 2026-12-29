package controller

import (
	"context"
	"slices"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Lists the live connections of the providers again after a derivation
// withdrew or moved their derived locations (taskworker DeriveLocations;
// model/derived_location_relisting.go): each where SetConnectionLocation would
// list it now, by the precedence of connect/GEOMAP.md §6 -- the derived place
// while the listing's country rule admits it (derivedLocationRefusal), then a
// fresh egress probe where probedLocationPreferred prefers it, then the
// lookup. The lookup a connection stored as its genesis stands in for the
// lookup a connect makes of its address, which it is. A connection already
// listed there is left as it is, and so is one whose lookup row cannot be
// read, which its next connect places. Returns the connections moved.
//
// A failure is logged and ends the relisting: the derivation is already
// stored, and every connection it did not reach is listed again at its next
// connect, as before relisting existed.
func RelistConnectionsAfterDerivation(ctx context.Context, clientIds []server.Id) (relisted int) {
	if len(clientIds) == 0 {
		return 0
	}
	if r := server.HandleError(func() {
		listings := model.GetLiveConnectionListings(ctx, clientIds)
		if len(listings) == 0 {
			return
		}
		derivedLocations := model.GetProviderDerivedLocations(ctx, clientIds)
		egresses := model.GetFreshProviderEgressLocations(ctx, clientIds, server.NowUtc().Add(-model.ProviderEgressLocationMaxAge))
		genesisLocationIds := []server.Id{}
		for _, listing := range listings {
			genesisLocationIds = append(genesisLocationIds, listing.GenesisLocationId)
		}
		slices.SortFunc(genesisLocationIds, func(a server.Id, b server.Id) int {
			return a.Cmp(b)
		})
		genesisLocations := model.GetLocations(ctx, slices.Compact(genesisLocationIds))

		for _, listing := range listings {
			if ctx.Err() != nil {
				return
			}
			lookup := genesisLocations[listing.GenesisLocationId]
			if lookup == nil {
				continue
			}
			egress := egresses[listing.ClientId]
			locationId := lookup.LocationId
			keepGenesis := true
			if derived := derivedLocations[listing.ClientId]; derived != nil && derivedLocationRefusal(derived, lookup, egress) == "" {
				locationId = derived.LocationId
			} else if egress != nil && probedLocationPreferred(egress, lookup) {
				locationId = egress.LocationId
				keepGenesis = false
			}
			if model.RelistConnection(ctx, listing, locationId, keepGenesis) {
				relisted += 1
			}
		}
	}); r != nil {
		glog.Infof("[derive]relisting stopped after %d connections; the rest are listed again at their next connect. err = %v\n", relisted, r)
	}
	return relisted
}
