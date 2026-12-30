package routeidempotency

import (
	"time"

	"github.com/urnetwork/server/v2026/router"
)

// The record settings of POST /network/extender-activate (routes.go). Its
// handler runs as long as its probe of the caller, up to the tcp challenge and
// then the webrtc test (controller TcpChallengeTimeout and
// ExtenderActivateProbeTimeout), then stores the activation, so the claim and
// the wait the defaults size for handlers that answer in a second or two do
// not fit it. Its answer is kept as long as the defaults keep one: the
// activator's post is one operation, which ends within its 60 s request budget
// (connect ExtenderActivatorSettings.IdempotentOperation), and no later post
// carries its key. A new instance on every call.
func extenderActivateIdempotencySettings() *router.IdempotencySettings {
	settings := router.DefaultIdempotencySettings()
	// past the activator's 60 s request budget (connect
	// ExtenderActivatorSettings.RequestTimeout) and the store's transaction
	// retries, so an activation never outlives its claim and a repeat never
	// probes beside it
	settings.ClaimTimeout = 3 * time.Minute
	// a resend that meets the activation still probing waits for its answer
	// instead of being answered in progress: past the probe and the store,
	// and inside the api's 30 s write timeout (api run.go)
	settings.PendingWaitTimeout = 20 * time.Second
	return settings
}
