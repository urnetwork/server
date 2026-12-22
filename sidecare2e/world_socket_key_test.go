//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

// Shared socket setup for user journeys that publish encrypted config through
// the hosted sequencer.

package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A socket key can follow the bootstrap base in the same minute.
func saveWorldSocketKey(ctx context.Context, t testing.TB, world *World, writer *sidecar.ConfigWriter, wire []byte) *bridge.AuthPin {
	t.Helper()
	pin, err := saveWorldBase(ctx, world.Settings().RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		return writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadSocketKeyPath, wire)
		})
	})
	if err != nil {
		t.Fatalf("save the private socket key: %v", err)
	}
	return pin
}
