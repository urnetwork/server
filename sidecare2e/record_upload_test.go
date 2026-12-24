//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// Uploads record whole. The store answers a push past its write budget 429 with nothing refused, and the device sends
// it again; any other refusal is the upload's.
func flushAttachRecord(ctx context.Context, record *sidecar.SidecarRecord) error {
	var refused error
	if err := s5Wait(ctx, func() error {
		refused = record.Flush(ctx)
		if code, ok := sidecar.RecordStreamRefusalCode(refused); ok && code == protocol.EvsRefusalCode_EVS_REFUSAL_RESOURCE_EXHAUSTED {
			return refused
		}
		return nil
	}); err != nil {
		return err
	}
	return refused
}
