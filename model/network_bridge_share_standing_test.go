package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A network's first invite at an api process finds its standing still being read (NET-4). The invite waits for it: a
// network in good standing shares, one on probation is refused, and one whose standing never comes is refused too.
func TestNetworkBridgeShareWaitsForItsStanding(t *testing.T) {
	ctx := context.Background()
	settings := DefaultNetworkBridgeShareSettings()
	settings.StandingPollInterval = time.Millisecond
	for _, c := range []struct {
		name string
		// asks answered as unknown before the standing is known; negative is every one
		unknownCount int
		allowed      bool
		waitTimeout  time.Duration
		refused      bool
	}{
		{name: "known", allowed: true, waitTimeout: time.Minute},
		{name: "read after two asks", unknownCount: 2, allowed: true, waitTimeout: time.Minute},
		{name: "probation read after two asks", unknownCount: 2, waitTimeout: time.Minute, refused: true},
		{name: "never read", unknownCount: -1, allowed: true, waitTimeout: time.Millisecond, refused: true},
	} {
		asked := 0
		restore := Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
			asked++
			if c.unknownCount < 0 || asked <= c.unknownCount {
				return false, ErrAbuseStandingUnknown
			}
			return c.allowed, nil
		})
		settings.StandingWaitTimeout = c.waitTimeout
		err := awaitNetworkBridgeShareOutbound(ctx, server.NewId(), settings)
		restore()
		if refused := errors.Is(err, ErrNetworkBridgeShareOutboundRefused); refused != c.refused || (err != nil) != c.refused {
			t.Errorf("%s: %v", c.name, err)
		}
		if 0 <= c.unknownCount && asked != c.unknownCount+1 {
			t.Errorf("%s: asked %d times", c.name, asked)
		}
	}
}
