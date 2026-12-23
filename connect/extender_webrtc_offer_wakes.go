package connect

import (
	"context"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The wakes of an exchange process's relays of webrtc extender carrier offers
// (connect/EXTENDER.md S8, model/extender_webrtc_relay_model.go). The prober
// adds an offer to the client's offer set and then wakes the client's exchange
// process on its offer channel, which kicks the client's relay listener.
//
// An offer nobody took expires with its prober's wait, within seconds. So most
// kicks of a resync find nothing, and a kick starts a worker only for that pass
// (extenderWebRtcRelayListener).
func newExtenderWebRtcOfferWakes(
	ctx context.Context,
	channel string,
	subscriptionSettings *server.RedisShardSubscriptionSettings,
	subscriptionSource *server.RedisShardSubscriptionSource,
	resyncSpreadTimeout time.Duration,
) *clientWakes {
	return newClientWakes(
		ctx,
		channel,
		model.ParseExtenderWebRtcOfferWake,
		nil,
		subscriptionSettings,
		subscriptionSource,
		resyncSpreadTimeout,
	)
}
