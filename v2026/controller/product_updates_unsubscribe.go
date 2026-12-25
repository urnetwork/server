package controller

// An unsubscribe that Brevo reports.

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// unsubscribeProductUpdates turns product updates off for every network the
// address signs in to or gave for them, and queues the syncs that take those
// networks' addresses off Brevo's lists, all in one transaction. Returns the
// networks.
func unsubscribeProductUpdates(ctx context.Context, email string, now time.Time) (networkIds []server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		networkIds = model.AccountProductUpdatesUnsubscribeForEmailInTx(tx, ctx, email, now)
		// an address on file for a network with no email login ends too
		for _, ended := range model.UnsubscribeProductUpdatesEmailForEmailInTx(tx, ctx, email, now) {
			if !slices.Contains(networkIds, ended.NetworkId) {
				networkIds = append(networkIds, ended.NetworkId)
			}
		}
		for _, networkId := range networkIds {
			scheduleSyncProductUpdatesForNetworkInTx(tx, ctx, networkId)
		}
	})
	return
}
