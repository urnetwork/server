//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"github.com/urnetwork/server/sidecart3"
)

// Each log-reading service in this world uses the same build as its devices.
// Advertise those features in the fixture so it accepts the devices' signed bootstrap bases.
func worldAuthFeaturesForBuild() string {
	return sidecart3.T3WorldAuthFeaturesYaml()
}
