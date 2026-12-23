package model

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// A payment's notice posts no network name: the notice read the paying
// network's name and posted it to the sales channel, which is outside the
// services (2026-12-09 review).
func TestDeliverSalesPaymentNoticePostsNoNetworkName(t *testing.T) {
	slack := newSalesTestSlack(t)
	t.Cleanup(Testing_SetSalesPaymentNoticeFounder(func(context.Context, server.Id) bool { return false }))
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId := server.NewId()
		networkName := "synthetic-sales-notice-network"
		Testing_CreateNetwork(ctx, networkId, networkName, server.NewId())

		notice := salesTestNotice("stripe_invoice/in_synthetic")
		notice.NetworkId = &networkId
		connect.AssertEqual(t, deliverSalesPaymentNotice(notice), SalesPaymentNoticeResultOk)
		posts := slack.posts()
		connect.AssertNotEqual(t, len(posts), 0)
		if post := posts[len(posts)-1]; strings.Contains(post, networkName) || strings.Contains(post, networkId.String()) {
			t.Fatalf("the notice names the network: %q", post)
		}
	})
}
