package perfvardevice

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/sdk/v2026"
)

// A provider whose exit never came up is given out again after this long.
const oneExitOfferAgainTime = 20 * time.Second

// Gives a device its one provider once (Config.OneExit), so that the device has
// one exit and all it carries shares it.
//
// The device asks for its quality window several times at once, and beside that
// for a speed window and for a window of tcp exits. Each answer with the
// provider would be a further exit through it, so only the first request of the
// quality window has one. The provider is given out again only when the device
// has held no exit for oneExitOfferAgainTime. offerCount tells the test: more
// than one offer means that the device may have had more than one exit.
type oneExitDiscovery struct {
	base connect.NetworkProviderDiscovery
	// set once the device is made, before it has a destination to ask for
	device     atomic.Pointer[sdk.DeviceLocal]
	offerCount atomic.Int64

	stateLock sync.Mutex
	// the last offer, or the last request that found the device with an exit
	heldTime time.Time
}

func (self *oneExitDiscovery) FindProviders2(ctx context.Context, token string, args *connect.FindProviders2Args) (*connect.FindProviders2Result, error) {
	otherWindow := args != nil && (args.RankMode == "speed" ||
		args.Select != nil && args.Select.Protocol == connect.ProviderProtocolCapabilityTcp)
	if otherWindow || !self.takeOffer() {
		return &connect.FindProviders2Result{Providers: []*connect.FindProvidersProvider{}}, nil
	}
	result, err := self.base.FindProviders2(ctx, token, args)
	if err != nil || result == nil || len(result.Providers) == 0 {
		// nothing was given out: the next request may have it
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.heldTime = time.Time{}
		return result, err
	}
	self.offerCount.Add(1)
	return result, nil
}

func (self *oneExitDiscovery) takeOffer() bool {
	exitCount := len(liveExits(self.device.Load()))
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if exitCount == 0 && (self.heldTime.IsZero() || oneExitOfferAgainTime <= time.Since(self.heldTime)) {
		self.heldTime = time.Now()
		return true
	}
	if 0 < exitCount {
		self.heldTime = time.Now()
	}
	return false
}

// The exits a device holds, each as its window and its id there. The id is the
// session's, not the provider's: a second session with one provider is a second
// exit.
func liveExits(device *sdk.DeviceLocal) []string {
	live := []string{}
	if device == nil {
		return live
	}
	if exits := device.GetExits(); exits != nil {
		for index := range exits.Len() {
			if exit := exits.Get(index); !exit.Done && exit.ClientId != nil {
				live = append(live, exit.WindowType+" "+exit.ClientId.String())
			}
		}
	}
	return live
}
