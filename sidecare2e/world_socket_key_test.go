//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

// Shared socket setup for user journeys that publish encrypted config through
// the hosted sequencer.

package sidecare2e

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// A socket key can follow the bootstrap base in the same minute. Honor the
// sequencer's typed retry time within the world's config write deadline.
func saveWorldSocketKey(ctx context.Context, t testing.TB, world *World, writer *sidecar.ConfigWriter, wire []byte) *bridge.AuthPin {
	t.Helper()
	saveCtx, cancel := context.WithTimeout(ctx, world.Settings().RateLimitWaitTimeout)
	defer cancel()
	for {
		pin, err := writer.SaveHead(saveCtx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadSocketKeyPath, wire)
		})
		if err == nil {
			return pin
		}
		var refusal *sidecar.SidecarApiError
		if !errors.As(err, &refusal) || refusal.Status != http.StatusTooManyRequests || refusal.RetryAfterMs == 0 {
			t.Fatalf("save the private socket key: %v", err)
		}
		select {
		case <-saveCtx.Done():
			t.Fatalf("wait to save the private socket key: %v", saveCtx.Err())
		case <-time.After(time.Duration(refusal.RetryAfterMs) * time.Millisecond):
		}
	}
}
