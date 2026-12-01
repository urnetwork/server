//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"fmt"
	"strings"

	"github.com/urnetwork/sidecar"
)

// Each log-reading service in this world uses the same build as its devices.
// Advertise those features in the fixture so it accepts the devices' signed bootstrap bases.
func worldAuthFeaturesForBuild() string {
	features := "[" + strings.Join(sidecar.AuthFeaturesImplemented().Names(), ", ") + "]"
	return fmt.Sprintf("  auth_features: {api: %s, evs: %s, gkm: %s, mxedge: %s, compute: %s}", features, features, features, features, features)
}
