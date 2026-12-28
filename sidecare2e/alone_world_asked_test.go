//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_asked_test.go -- what the apps asked of compute (alone_world_ingress_test.go), so that a journey sees whether an
// app asks for what its person doesn't have, and the lost answers to whether they have Sidecar.

import (
	"context"
	"encoding/json"
	"strconv"
)

type aloneAsked struct{}

func (aloneAsked) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	// the paths that the network's apps asked of compute, in order
	of("/compute/asked", func(_ context.Context, value func(name string) string) (string, error) {
		encoded, err := json.Marshal(aloneComputeAsked.of(value("network_id")))
		return string(encoded), err
	})
	// loses the answers to whether the network has Sidecar with lose=true, and tells how many were lost until now
	of("/shell/lose", func(_ context.Context, value func(name string) string) (string, error) {
		lose, err := strconv.ParseBool(value("lose"))
		if err != nil {
			return "", err
		}
		return strconv.Itoa(aloneShellAsked.lose(value("network_id"), lose)), nil
	})
}
