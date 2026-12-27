//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_asked_test.go -- what the apps asked of compute (alone_world_ingress_test.go), so that a journey sees whether an
// app asks for what its person doesn't have.

import (
	"context"
	"encoding/json"
)

type aloneAsked struct{}

func (aloneAsked) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	// the paths that the network's apps asked of compute, in order
	of("/compute/asked", func(_ context.Context, value func(name string) string) (string, error) {
		encoded, err := json.Marshal(aloneComputeAsked.of(value("network_id")))
		return string(encoded), err
	})
}
