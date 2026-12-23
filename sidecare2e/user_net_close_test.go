//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar"
)

// What the NET cases tell the shared close, those on a bridge world and those on the variant worlds alike.
// Keeps the entries client holds of its network's log for the close, before the next save of its configuration.
func hearUserNetLog(ctx context.Context, t testing.TB, closing *caseClose, client *sidecar.ConfigClient) {
	t.Helper()
	if err := closing.hearLog(ctx, client); err != nil {
		t.Fatalf("read the network's log: %v", err)
	}
}

// Keeps what a device showed its person for the close, which holds it to every part.
func showUserNet(closing *caseClose, device string, what string, screen string, parts ...string) {
	closing.Screens().Showed(device, what, screen)
	closing.Screens().Says(device, what, parts...)
}
