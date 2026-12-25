package model

import (
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

// The adopt codes a caller may create (owner 2026-12-11, "Accept all
// recommendations", idempotency item 18). POST /device/create-adopt-code reads
// no credential, and each call stores a code and a secret that live
// AdoptCodeExpireTimeout. Nothing limited it: a caller could store codes
// without end, under a new idempotency key each time or none.
//
// It is budgeted as the other routes that read no credential and store or
// look up a row per call are (onboarding_rate_limit.go: POST /onboarding/click
// and GET /onboarding/feedback/{token}; referral_code_validate_rate_limit.go:
// POST /referral-code/validate): by the caller's client network, the /29 or
// /56 every caller limiter buckets by (server.RateLimitClient), which leaves
// infrastructure subnets out of the address budget, and by a ceiling on all
// callers together, so a botnet cannot spread thin under the first. A request
// whose address cannot be read is let through, as those routes let it through.
//
// The history is a sliding window that a refused request is recorded in too
// (server.CheckIpRateLimitAttempt): a caller that keeps asking stays refused,
// and one that stops for the window is admitted again.

// The adopt code budgets.
type DeviceAdoptCodeLimitSettings struct {
	// The codes one client network may create in AddressWindow. A device shows
	// one code and asks for another when it ends, after 15 minutes, or when
	// its screen opens again, so the 60 in 10 minutes of the onboarding and
	// referral checks leave room for a household or a shop setting up many
	// devices behind one address. Must be positive.
	AddressLimit  int
	AddressWindow time.Duration
	// The codes all callers together may create in GlobalWindow: the 6000 a
	// minute of the onboarding and referral checks. Must be positive.
	GlobalLimit  int
	GlobalWindow time.Duration
}

// Returns a new instance every call.
func DefaultDeviceAdoptCodeLimitSettings() *DeviceAdoptCodeLimitSettings {
	return &DeviceAdoptCodeLimitSettings{
		AddressLimit:  60,
		AddressWindow: 10 * time.Minute,
		GlobalLimit:   6000,
		GlobalWindow:  time.Minute,
	}
}

// The address and global histories share this tag, so the attempt script runs
// on one cluster slot.
const deviceAdoptCodeRateLimitHashTag = "device_adopt_code"

// Records one adopt code request of the caller at now, and refuses it with a
// 429 once its client network, or all callers together, have spent their
// budget. A rate limit store that fails lets the request through: the budget
// stops a flood, and a device must not fail to show its code because Redis
// did.
func checkDeviceAdoptCodeLimit(clientSession *session.ClientSession, now time.Time, settings *DeviceAdoptCodeLimitSettings) error {
	rateLimitClient, err := server.NewRateLimitClient(clientSession.ClientAddress)
	if err != nil {
		// a deferred session carries only its address's stored hash, and
		// keeps that address's budget
		clientAddressHash, _, err := clientSession.ClientAddressHashPort()
		if err != nil {
			return nil
		}
		rateLimitClient = server.NewStoredRateLimitClient(clientAddressHash)
	}
	_, allowed, err := server.CheckIpRateLimitAttempt(
		clientSession.Ctx,
		rateLimitClient,
		deviceAdoptCodeRateLimitHashTag,
		now,
		server.IpRateLimitAttemptSettings{
			KeyPrefix:       "device_adopt_code.",
			AddressLookback: settings.AddressWindow,
			// the history counts the current request and refuses at its
			// threshold; the settings count the requests allowed
			AddressLimit:   settings.AddressLimit + 1,
			GlobalLookback: settings.GlobalWindow,
			GlobalLimit:    settings.GlobalLimit + 1,
		},
	)
	if err != nil {
		if glog.V(1) {
			glog.Infof("[device]adopt code limit not counted: %s\n", err)
		}
		return nil
	}
	if !allowed {
		// the history does not say which budget refused, so the message names
		// neither, and the wait is the longer window
		return &rateLimitError{
			message:           "429 Too many adopt codes have been created recently. Please try again in a few minutes.",
			retryAfterSeconds: int(max(settings.AddressWindow, settings.GlobalWindow) / time.Second),
		}
	}
	return nil
}
