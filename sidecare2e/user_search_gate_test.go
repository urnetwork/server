//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

// A web search engine's gate as an operator records it, for the worlds whose broker admits searches: an engine whose
// gate has not passed is closed to them (DESIGN-COMPUTE §21.3).

import (
	"context"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// Records that Parallel's gate passed at now. A broker that has read its providers reads it within StatusMaxAge.
func passUserSearchGate(t testing.TB, ctx context.Context, db operator.Db, now time.Time) {
	t.Helper()
	provider := computeservice.ComputeProviderId(sidecar.WebSearchEngineParallel)
	gate, found := computeservice.ComputeProviderGateOf(provider)
	if !found {
		t.Fatalf("%s has no gate", provider)
	}
	if _, err := computeservice.NewComputeProviderStore(db, nil).RecordGate(ctx, provider,
		&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "journeys"}, now); err != nil {
		t.Fatalf("pass the gate of %s: %v", provider, err)
	}
}
