//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

// The storage engines of the journeys' apps. The apps that a person installs link them, so a free network's phone holds
// its own store; this program is no such build and names them here.

import (
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar/storageengines"
)

func init() {
	sdk.UseSidecarStorageEnginesForTest(storageengines.New)
}
